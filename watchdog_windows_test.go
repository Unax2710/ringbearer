package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// superviseCmd runs the test binary as `ringbearer run --supervise` (see TestMain) on its own logs folder.
func superviseCmd(t *testing.T, cfg, logs, addr string) *exec.Cmd {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "run", "--supervise", "-addr", addr, "-logs", logs, "-config", cfg)
	cmd.Env = append(os.Environ(), "RINGBEARER_TEST_MAIN=1")
	return cmd
}

// startSupervisor starts a supervisor on a free port and a temp folder, and stops it at cleanup
// through the stop-on-purpose path (which never touches the registry or another logs folder).
func startSupervisor(t *testing.T) (cfg, logs string, o options, cmd *exec.Cmd) {
	dir := t.TempDir()
	cfg, logs = filepath.Join(dir, "relay.json"), filepath.Join(dir, "logs")
	if err := os.WriteFile(cfg, []byte(`{"mcpServers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o = options{addr: ln.Addr().String()}
	ln.Close()
	cmd = superviseCmd(t, cfg, logs, o.addr)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopSupervisor(logs)
		cmd.Wait()
		waitFor(func() bool { return !answers(o) }, 5*time.Second) // the relay holds relay.log until it is gone
		time.Sleep(500 * time.Millisecond)
	})
	if !waitReady(o, 10*time.Second) {
		t.Fatalf("the relay does not answer on %s", o.addr)
	}
	return
}

func waitFor(cond func() bool, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

func readPID(logs string) int {
	raw, _ := os.ReadFile(pidFile(logs))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}

var dogLine = regexp.MustCompile(`watchdog started, pid (\d+)`)

// dogPID returns the pid of the last watchdog started, from watch.log.
func dogPID(logs string) int {
	raw, _ := os.ReadFile(filepath.Join(logs, "watch.log"))
	m := dogLine.FindAllStringSubmatch(string(raw), -1)
	if len(m) == 0 {
		return 0
	}
	pid, _ := strconv.Atoi(m[len(m)-1][1])
	return pid
}

func TestSupervisorRestartedWhenKilled(t *testing.T) {
	cfg, logs, o, cmd := startSupervisor(t)
	var dog int
	if !waitFor(func() bool { dog = dogPID(logs); return dog != 0 }, 5*time.Second) {
		t.Fatal("no watchdog started")
	}
	time.Sleep(2 * time.Second)
	t.Logf("watchdog working set: %.1f MB (test binary)", float64(processMemory(uint32(dog)))/(1<<20))

	// A second supervisor on the same logs folder (Run key + install, two restarters) exits at once.
	dup := superviseCmd(t, cfg, logs, o.addr)
	if err := dup.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- dup.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("duplicate supervisor: %v", err)
		}
	case <-time.After(5 * time.Second):
		dup.Process.Kill()
		t.Error("a second supervisor on the same logs folder kept running")
	}

	sup := readPID(logs)
	cmd.Process.Kill() // like Task Manager's End task
	cmd.Wait()
	start := time.Now()
	if !waitFor(func() bool { p := readPID(logs); return p != 0 && p != sup && answers(o) }, 10*time.Second) {
		t.Fatalf("the relay did not come back within 10 s after killing supervisor %d", sup)
	}
	t.Logf("back in %v", time.Since(start).Round(100*time.Millisecond))
}

func TestSupervisorStopOnPurpose(t *testing.T) {
	_, logs, o, cmd := startSupervisor(t)
	var dog int
	if !waitFor(func() bool { dog = dogPID(logs); return dog != 0 }, 5*time.Second) {
		t.Fatal("no watchdog started")
	}
	if err := stopSupervisor(logs); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if !waitFor(func() bool { return !answers(o) }, 3*time.Second) {
		t.Fatal("the relay still answers after the stop")
	}
	time.Sleep(8 * time.Second) // a restart would happen within a few seconds
	if answers(o) || namedExists(objectName(logs, "sup")) {
		t.Fatal("something came back after a stop on purpose")
	}
	if p, err := os.FindProcess(dog); err == nil {
		p.Release()
		t.Errorf("watchdog %d still running", dog)
	}
}

// stopSupervisor waits while a watchdog is starting a supervisor ("dog") or one runs ("sup"), and reports
// a supervisor it could not stop, keeping its pid file.
func TestStopSupervisorWaitsAndReports(t *testing.T) {
	logs := t.TempDir()
	os.WriteFile(pidFile(logs), []byte("999999999"), 0o644) // no such process: taskkill does nothing
	dog, _, err := createNamed(objectName(logs, "dog"))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(time.Second, func() { syscall.CloseHandle(dog) })
	start := time.Now()
	if err := stopSupervisor(logs); err != nil || time.Since(start) < time.Second {
		t.Fatalf("returned after %v with %v; want nil after the watchdog's object went", time.Since(start), err)
	}

	os.WriteFile(pidFile(logs), []byte("999999999"), 0o644)
	sup, _, _ := createNamed(objectName(logs, "sup"))
	defer syscall.CloseHandle(sup)
	if err := stopSupervisor(logs); err == nil {
		t.Fatal("a supervisor still running must be reported")
	}
	if _, err := os.Stat(pidFile(logs)); err != nil {
		t.Error("the pid file must be kept when the stop failed")
	}
}
