//go:build darwin

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// hideWindow (name shared with Windows) puts the child in its own process group.
// shortcut: macOS has no Pdeathsig, so children outlive a killed relay; most MCP servers exit on the stdin EOF, add a kqueue watcher if not.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// ps execs on every scan: cache for 1 s, clearly below the 2 s dashboard poll.
const usageTTL = time.Second

// superviseAttr: nothing, the relay must stay in the supervisor's process group.
func superviseAttr(*exec.Cmd) {}

func groupUsage(pgid int) (uint64, time.Duration) { return psGroupUsage(pgid) }

// relayMemory returns the resident set of the relay itself (exec of ps, called once per dashboard poll).
func relayMemory() uint64 {
	out, err := psCmd("-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	return kb * 1024
}

// psCmd forces the C locale: ps prints a decimal comma in TIME under e.g. fr_FR.
func psCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("ps", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd
}

func psGroupUsage(pgid int) (uint64, time.Duration) {
	out, err := psCmd("-ax", "-o", "pgid=,rss=,time=").Output()
	if err != nil {
		return 0, 0
	}
	return groupPS(string(out), pgid)
}
