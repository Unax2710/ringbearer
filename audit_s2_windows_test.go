package main

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// startSleeper starts a process with the same image as the test binary, as a `ringbearer bridge` has the same image
// as the supervisor. done is closed when it exits.
func startSleeper(t *testing.T) (*exec.Cmd, chan struct{}) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "RINGBEARER_TEST_EXIT=sleep") // sleeps a minute
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { cmd.Process.Kill(); <-done })
	return cmd, done
}

// S2 (audit 2026-11-30): a stale supervisor.pid whose pid now belongs to another ringbearer process (a bridge started
// by Claude Desktop) must not get that process killed by install. The recorded supervisor is still stopped.
func TestStopSupervisorSparesReusedPID(t *testing.T) {
	dir := t.TempDir()

	reused, done := startSleeper(t)
	if err := os.WriteFile(pidFile(dir), []byte(strconv.Itoa(reused.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour) // written by a supervisor that died before this process started
	if err := os.Chtimes(pidFile(dir), old, old); err != nil {
		t.Fatal(err)
	}
	stopSupervisor(dir)
	select {
	case <-done:
		t.Fatal("killed a process started after the pid file was written: the pid was reused")
	case <-time.After(2 * time.Second):
	}

	sup, done := startSleeper(t)
	if err := os.WriteFile(pidFile(dir), []byte(strconv.Itoa(sup.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	stopSupervisor(dir)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the supervisor recorded in the pid file was not stopped")
	}
}
