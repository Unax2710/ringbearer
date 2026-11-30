package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const syncBase = "http://127.0.0.1:8801"

func TestSyncDenied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	orig := `{
  "model": "opus",
  "deniedMcpServers": [
    { "serverName": "mine" },
    { "serverUrl": "http://127.0.0.1:8801/servers/b/mcp" },
    { "serverUrl": "http://127.0.0.1:8801/servers/other/mcp" }
  ],
  "theme": "dark"
}
`
	os.WriteFile(path, []byte(orig), 0o644)

	// a disabled: added. b enabled again: its entry goes. "mine" and "other" (not in relay.json) stay.
	denied, err := syncDenied(path, syncBase, map[string]bool{"a": true, "b": false, "my server": true})
	if err != nil || !reflect.DeepEqual(denied, []string{"a", "my server"}) {
		t.Fatalf("denied %q, %v", denied, err)
	}
	got, _ := os.ReadFile(path)
	want := `{
  "model": "opus",
  "deniedMcpServers": [
    {
      "serverName": "mine"
    },
    {
      "serverUrl": "http://127.0.0.1:8801/servers/other/mcp"
    },
    {
      "serverUrl": "http://127.0.0.1:8801/servers/a/mcp"
    },
    {
      "serverUrl": "http://127.0.0.1:8801/servers/my%20server/mcp"
    }
  ],
  "theme": "dark"
}
`
	if string(got) != want {
		t.Fatalf("settings:\n%s", got)
	}
	if bak, _ := os.ReadFile(path + ".bak"); string(bak) != orig {
		t.Errorf("first backup: %q", bak)
	}

	// Same state: nothing written.
	st1, _ := os.Stat(path)
	time.Sleep(20 * time.Millisecond)
	if denied, err := syncDenied(path, syncBase, map[string]bool{"a": true, "b": false, "my server": true}); err != nil || denied != nil {
		t.Fatalf("no change expected: %q %v", denied, err)
	}
	if st2, _ := os.Stat(path); !st2.ModTime().Equal(st1.ModTime()) {
		t.Error("rewritten without a change")
	}

	// Everything enabled: only the user's entries remain; the backup is not replaced.
	if denied, err := syncDenied(path, syncBase, map[string]bool{"a": false, "my server": false}); err != nil || denied == nil || len(denied) != 0 {
		t.Fatalf("enable all: %q %v", denied, err)
	}
	got, _ = os.ReadFile(path)
	if strings.Contains(string(got), "/servers/a/") || !strings.Contains(string(got), "/servers/other/") || !strings.Contains(string(got), `"mine"`) {
		t.Errorf("after enable all:\n%s", got)
	}
	if bak, _ := os.ReadFile(path + ".bak"); string(bak) != orig {
		t.Error("backup replaced")
	}
}

func TestSyncDeniedKeyLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	os.WriteFile(path, []byte(`{"theme":"dark"}`), 0o644)
	if _, err := syncDenied(path, syncBase, map[string]bool{"a": true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), `"deniedMcpServers"`) {
		t.Fatalf("key not added:\n%s", got)
	}
	// Only this relay's entries in it: the key goes with them.
	if _, err := syncDenied(path, syncBase, map[string]bool{"a": false}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "{\n  \"theme\": \"dark\"\n}\n" {
		t.Errorf("key left:\n%s", got)
	}
}

func TestSyncDeniedNoWrite(t *testing.T) {
	dir := t.TempDir()

	// No Claude Code folder: nothing created.
	missing := filepath.Join(dir, "no-claude", "settings.json")
	if d, err := syncDenied(missing, syncBase, map[string]bool{"a": true}); err != nil || d != nil {
		t.Fatalf("%q %v", d, err)
	}
	if _, err := os.Stat(filepath.Dir(missing)); err == nil {
		t.Error("folder created")
	}

	// Folder but no file, nothing disabled: no file.
	path := filepath.Join(dir, "settings.json")
	if d, err := syncDenied(path, syncBase, map[string]bool{"a": false}); err != nil || d != nil || fileExists(path) {
		t.Fatalf("%q %v", d, err)
	}
	// ... and one disabled: the file is created, without a .bak.
	if _, err := syncDenied(path, syncBase, map[string]bool{"a": true}); err != nil || !fileExists(path) || fileExists(path+".bak") {
		t.Fatal(err)
	}

	// Not valid JSON, or a deniedMcpServers that is not a list: error, file untouched.
	for _, bad := range []string{`{"model": `, `{"deniedMcpServers": {"x": 1}}`} {
		os.WriteFile(path, []byte(bad), 0o644)
		if _, err := syncDenied(path, syncBase, map[string]bool{"a": true}); err == nil {
			t.Errorf("%s: accepted", bad)
		}
		if got, _ := os.ReadFile(path); string(got) != bad {
			t.Errorf("%s: rewritten to %s", bad, got)
		}
	}
}

// Dashboard path: saving relay.json reloads the registry, which updates Claude Code's settings.
func TestReloadSyncsClaude(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "claude", "settings.json")
	os.MkdirAll(filepath.Dir(settings), 0o755)
	old := claudeSettingsFile
	claudeSettingsFile = func() (string, error) { return settings, nil }
	t.Cleanup(func() { claudeSettingsFile = old })

	cfg := filepath.Join(dir, "relay.json")
	os.WriteFile(cfg, []byte(`{"mcpServers":{"t":{"command":"x","enabled":false}}}`), 0o644)
	reg := &registry{cfgPath: cfg, logDir: dir, servers: map[string]*server{}, claude: &claudeSync{base: syncBase, cfgPath: cfg}}
	if err := reg.reload(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(settings); !strings.Contains(string(got), syncBase+"/servers/t/mcp") {
		t.Fatalf("settings after reload:\n%s", got)
	}
	if reg.claude.pending {
		t.Error("still pending after a successful sync")
	}

	// A failed sync stays pending and is applied by a later run (the watch tick), from the current relay.json.
	os.WriteFile(settings, []byte(`{"model": `), 0o644)
	os.WriteFile(cfg, []byte(`{"mcpServers":{"t":{"command":"x","enabled":false},"u":{"command":"x","enabled":false}}}`), 0o644)
	reg.reload()
	if !reg.claude.pending {
		t.Fatal("a failed sync must stay pending")
	}
	os.WriteFile(settings, []byte(`{}`), 0o644)
	reg.claude.run()
	if got, _ := os.ReadFile(settings); reg.claude.pending || !strings.Contains(string(got), "/servers/u/mcp") {
		t.Fatalf("retry: pending %v\n%s", reg.claude.pending, got)
	}

	// Without -sync-claude, nothing touches the settings.
	os.Remove(settings)
	reg = &registry{cfgPath: cfg, logDir: dir, servers: map[string]*server{}}
	if err := reg.reload(); err != nil || fileExists(settings) {
		t.Fatalf("written without -sync-claude: %v", err)
	}
}
