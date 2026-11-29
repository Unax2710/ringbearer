package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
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
	// Read the inherited handles first: they are valid only if the caller redirected them (status > f.txt).
	invalid := func(id int) bool {
		h, err := syscall.GetStdHandle(id)
		return err != nil || h == 0 || h == syscall.InvalidHandle
	}
	noOut, noErr := invalid(syscall.STD_OUTPUT_HANDLE), invalid(syscall.STD_ERROR_HANDLE)
	const attachParentProcess = ^uintptr(0)
	if r, _, _ := procAttachConsole.Call(attachParentProcess); r == 0 {
		return
	}
	// O_RDWR: a write-only handle fails GetConsoleMode, and Go then writes bytes instead of UTF-16 (garbled accents).
	con, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return
	}
	if noOut {
		os.Stdout = con
	}
	if noErr {
		os.Stderr = con
	}
	log.SetOutput(os.Stderr)
}

// shortcut: the Run key only starts the supervisor at logon; if the supervisor itself is killed
// nothing restarts it before the next logon. Upgrade to a scheduled task with a restart policy.
func registerAutostart(exe string, flags []string, logs string) error {
	// Idempotent: stop the previously registered instance (read before we overwrite it) and any on our logs dir.
	if old, ok := registeredLogs(); ok {
		stopSupervisor(old)
	}
	stopSupervisor(logs)
	_, o, _ := parseArgs(flags)
	for i := 0; i < 8 && answers(o.addr); i++ {
		time.Sleep(250 * time.Millisecond) // the killed relay needs a moment to release the port
	}
	if answers(o.addr) {
		return fmt.Errorf("address already in use (%s): another relay answers there; stop it or pass another -addr", o.addr)
	}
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

// stopSupervisor kills the supervisor recorded in <logs>/supervisor.pid, with its tree (relay, MCP servers).
// The image filter guards against the pid having been reused by another program.
func stopSupervisor(logs string) {
	p := pidFile(logs)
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
	if logs, ok := registeredLogs(); ok {
		stopSupervisor(logs)
	}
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
