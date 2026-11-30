package main

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// A child that could not be put in the Job must still be killed by kill(), directly.
func TestJobFallsBackToKillWhenAssignFails(t *testing.T) {
	orig := assignToJob
	assignToJob = func(uintptr, syscall.Handle) error { return syscall.ERROR_ACCESS_DENIED }
	t.Cleanup(func() { assignToJob = orig })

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

	j := attachJob(cmd.Process)
	if j.h != 0 {
		t.Fatal("the empty Job was kept after a failed assignment")
	}
	j.kill()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("kill() did not stop the child")
	}
	j.kill() // runChild and the supervisor call it again after Wait
}
