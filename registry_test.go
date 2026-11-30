package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A server disabled in the config must release its log file, and run and log again once re-enabled.
func TestDisabledServerReleasesLog(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("open file check: /proc/self/fd on Linux, rename on Windows; none on " + runtime.GOOS)
	}
	cfg := filepath.Join(t.TempDir(), "relay.json")
	exe, _ := os.Executable()
	write := func(s string) {
		if err := os.WriteFile(cfg, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	enabled := fmt.Sprintf(`{"mcpServers":{"gone":{"command":%q,"env":{"RELAY_FAKE_CHILD":"1"}}}}`, exe)
	write(enabled)
	// Outside t.TempDir: the re-enabled server still holds its log at the end, and Windows refuses to delete it.
	logDir, _ := os.MkdirTemp("", "relay-test-logs")
	reg := &registry{cfgPath: cfg, logDir: logDir, servers: map[string]*server{}}
	if err := reg.reload(); err != nil {
		t.Fatal(err)
	}
	old := reg.get("gone")
	t.Cleanup(old.stop)
	waitPid(t, old, 0) // its "started" event has opened the log
	path := old.logPath
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}

	write(`{"mcpServers":{"gone":{"command":"x","enabled":false}}}`)
	if err := reg.reload(); err != nil || reg.get("gone") != nil {
		t.Fatalf("gone should have been removed: %v", err)
	}
	waitStatus(t, old, "child stopped", func(st serverStatus) bool { return st.Pid == 0 })
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		open, how := logOpen(t, path)
		if !open {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log of the disabled server still open 3 s later: %s", how)
		}
	}

	// Re-enabled: a new server starts and logs again (on Windows, logOpen has moved the old file away).
	write(enabled)
	if err := reg.reload(); err != nil {
		t.Fatal(err)
	}
	again := reg.get("gone")
	if again == nil || again == old {
		t.Fatalf("gone should have been re-created: %p (old %p)", again, old)
	}
	t.Cleanup(again.stop)
	want := fmt.Sprintf("started, pid %d", waitPid(t, again, 0))
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("re-enabled server: %q not in its log:\n%s", want, b)
		}
	}
}

// logOpen reports whether this process still holds path open.
func logOpen(t *testing.T, path string) (bool, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		// Go opens files without FILE_SHARE_DELETE: renaming a file it holds open fails.
		if err := os.Rename(path, path+".moved"); err != nil {
			return true, "rename: " + err.Error()
		}
		return false, ""
	}
	want, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if target, err := os.Readlink("/proc/self/fd/" + fd.Name()); err == nil && target == want {
			return true, "/proc/self/fd/" + fd.Name() + " -> " + target
		}
	}
	return false, ""
}

// A config saved on disk is picked up by watch, through its modification time: no one calls reload.
// Disabled entries only, so no child runs, and the goroutine watch leaves behind finds nothing once the test is over.
func TestWatchReloadsOnMtimeChange(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "relay.json")
	write := func(s string) {
		if err := os.WriteFile(cfg, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"mcpServers":{"a":{"command":"x","enabled":false}}}`)
	reg := &registry{cfgPath: cfg, logDir: t.TempDir(), servers: map[string]*server{}}
	if err := reg.reload(); err != nil {
		t.Fatal(err)
	}
	go reg.watch() // never returns

	write(`{"mcpServers":{"b":{"command":"x","enabled":false}}}`)
	// Clearly later than the first save, whatever the file system's timestamp resolution.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(cfg, later, later); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		_, a := reg.lookup("a")
		_, b := reg.lookup("b")
		if b && !a {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("config changed on disk but not reloaded 10 s later (watch checks every 2 s): a disabled %v, b disabled %v", a, b)
		}
	}
}

// An entry without a command (a Claude Desktop "url" entry copied by hand) has nothing to run.
// It must be skipped at load, like the other invalid entries, instead of being restarted forever.
func TestReadConfigRejectsMissingCommand(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "relay.json")
	os.WriteFile(cfg, []byte(`{"mcpServers":{"web":{"url":"https://example.com/mcp"},"blank":{"command":"  "},"ok":{"command":"x"}}}`), 0o644)
	defs, invalid, _, err := readConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := defs["ok"]; !ok || len(defs) != 1 || !invalid["web"] || !invalid["blank"] {
		t.Fatalf("entries without a command must be invalid: defs %v, invalid %v", defs, invalid)
	}
}

// A name with '/' or '\', or "." / "..", sends <name>.log outside the logs folder or into a
// missing one, and the server's stderr is lost. Such names are refused at load. Other hand-written names (a space)
// keep working: clients escape them in the URL.
func TestReadConfigRejectsPathNames(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "relay.json")
	os.WriteFile(cfg, []byte(`{"mcpServers":{"org/srv":{"command":"x"},"a\\b":{"command":"x"},"..":{"command":"x"},
		"../x":{"command":"x"},"Watch":{"command":"x"},"my server":{"command":"x"},"ok":{"command":"x"}}}`), 0o644)
	defs, invalid, _, err := readConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, space := defs["my server"]
	_, ok := defs["ok"]
	if !space || !ok || len(defs) != 2 || !invalid["org/srv"] || !invalid[`a\b`] || !invalid[".."] || !invalid["../x"] || !invalid["Watch"] {
		t.Fatalf("names with a path separator or dots must be invalid, others kept: defs %v, invalid %v", defs, invalid)
	}
}
