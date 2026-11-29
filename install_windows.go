package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	runKey                 = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	runValue               = "ringbearer"
	createBreakawayFromJob = 0x01000000
)

var procAttachConsole = syscall.NewLazyDLL("kernel32.dll").NewProc("AttachConsole")

// attachConsole lets the -H windowsgui release exe print to the console it was started from.
// Not testable from Git Bash (mintty has no Win32 console to attach to).
func attachConsole() {
	const attachParentProcess = ^uintptr(0)
	if r, _, _ := procAttachConsole.Call(attachParentProcess); r == 0 {
		return
	}
	if f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
		os.Stdout, os.Stderr = f, f
	}
}

// shortcut: the Run key only starts the supervisor at logon; if the supervisor itself is killed
// nothing restarts it before the next logon. Upgrade to a scheduled task with a restart policy.
func registerAutostart(exe string, flags []string, logs string) error {
	stopSupervisor() // idempotent: a previous install must not keep the port
	args := append([]string{"run", "--supervise"}, flags...)
	if out, err := exec.Command("reg", "add", runKey, "/v", runValue, "/t", "REG_SZ", "/d", runCommandLine(exe, args), "/f").CombinedOutput(); err != nil {
		return fmt.Errorf("reg add: %v: %s", err, out)
	}
	// Start now, detached and without a console window: the supervisor outlives this process.
	// Breakaway keeps it out of the caller's job (a terminal or script closing it would kill us);
	// it fails if that job forbids breakaway, then start without.
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow | createBreakawayFromJob, HideWindow: true}
	if err := cmd.Start(); err != nil {
		cmd = exec.Command(exe, args...)
		hideWindow(cmd)
		if err := cmd.Start(); err != nil {
			return err
		}
	}
	return cmd.Process.Release()
}

// stopSupervisor kills the supervisor recorded in the pid file, with its tree (relay, MCP servers).
// The image filter guards against the pid having been reused by another program.
func stopSupervisor() {
	p, err := pidFile()
	if err != nil {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
		exe, _ := os.Executable()
		exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(pid), "/FI", "IMAGENAME eq "+filepath.Base(exe)).Run()
	}
	os.Remove(p)
}

func unregisterAutostart() error {
	stopSupervisor()
	if _, _, registered := autostartStatus(); registered {
		if out, err := exec.Command("reg", "delete", runKey, "/v", runValue, "/f").CombinedOutput(); err != nil {
			return fmt.Errorf("reg delete: %v: %s", err, out)
		}
	}
	return nil
}

func autostartStatus() (args []string, where string, ok bool) {
	out, err := exec.Command("reg", "query", runKey, "/v", runValue).Output()
	if err != nil {
		return nil, "no HKCU Run entry", false
	}
	for _, l := range strings.Split(string(out), "\n") {
		if _, v, found := strings.Cut(strings.TrimSpace(l), "REG_SZ"); found {
			return splitCommandLine(strings.TrimSpace(v)), "HKCU Run key", true
		}
	}
	return nil, "no HKCU Run entry", false
}
