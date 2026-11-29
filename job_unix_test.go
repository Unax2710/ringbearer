//go:build linux || darwin

package main

import (
	"bufio"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// startTree starts a shell that spawns a grandchild and prints its pid.
func startTree(t *testing.T) (*exec.Cmd, *job, int) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "sleep 300 & echo $!; wait")
	hideWindow(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	gc, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	return cmd, attachJob(cmd.Process), gc
}

func TestJobKillsGrandchild(t *testing.T) {
	cmd, j, gc := startTree(t)
	if !alive(gc) {
		t.Fatal("grandchild should be running")
	}
	j.kill()
	cmd.Wait() // reap the child; the orphaned grandchild is reaped by init
	deadline := time.Now().Add(5 * time.Second)
	for alive(gc) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(gc) {
		t.Fatal("grandchild survived kill()")
	}
}

func TestGroupPS(t *testing.T) {
	out := "  10   100 00:01.50\n  10   200 1-00:00:02\n  11   999 00:09.00\n"
	mem, cpu := groupPS(out, 10)
	if mem != 300*1024 || cpu != 24*time.Hour+3500*time.Millisecond {
		t.Fatalf("got %d, %v", mem, cpu)
	}
}
