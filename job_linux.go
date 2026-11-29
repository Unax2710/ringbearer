//go:build linux

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// hideWindow (name shared with Windows) puts the child in its own process group, and asks the kernel to kill it if the relay dies.
// Pdeathsig fires when the *thread* that forked exits, not the process. Go does not retire idle threads
// and the relay never locks a goroutine to a thread, so the forking thread lives as long as the relay: no LockOSThread needed.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

// shortcut: assumes the usual CLK_TCK of 100 ticks/s, read it with sysconf (needs cgo) if a platform differs.
const clockTick = time.Second / 100

// groupUsage walks /proc once and sums the processes whose pgrp is pgid.
func groupUsage(pgid int) (mem uint64, cpu time.Duration) {
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return 0, 0
	}
	page := uint64(os.Getpagesize())
	for _, d := range dirs {
		b, err := os.ReadFile("/proc/" + d.Name() + "/stat")
		if err != nil {
			continue // not a pid, or the process just exited
		}
		// The comm field may contain spaces and parentheses: parse after the last ')'.
		s := string(b)
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		// f[0]=state(3) f[2]=pgrp(5) f[11]=utime(14) f[12]=stime(15) f[21]=rss(24)
		if len(f) < 22 || f[2] != strconv.Itoa(pgid) {
			continue
		}
		ut, _ := strconv.ParseUint(f[11], 10, 64)
		st, _ := strconv.ParseUint(f[12], 10, 64)
		rss, _ := strconv.ParseUint(f[21], 10, 64)
		cpu += time.Duration(ut+st) * clockTick
		mem += rss * page
	}
	return
}

// relayMemory returns the resident set of the relay itself (the counterpart of the Windows working set).
func relayMemory() uint64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b)) // size resident shared ...
	if len(f) < 2 {
		return 0
	}
	pages, _ := strconv.ParseUint(f[1], 10, 64)
	return pages * uint64(os.Getpagesize())
}
