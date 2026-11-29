package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	runKey   = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	runValue = "ringbearer"
)

// shortcut: the Run key only starts the supervisor at logon; if the supervisor itself is killed
// nothing restarts it before the next logon. Upgrade to a scheduled task with a restart policy.
func registerAutostart(exe string, args []string, logs string) error {
	args = append([]string{"run", "--supervise"}, args[1:]...)
	if out, err := exec.Command("reg", "add", runKey, "/v", runValue, "/t", "REG_SZ", "/d", runCommandLine(exe, args), "/f").CombinedOutput(); err != nil {
		return fmt.Errorf("reg add: %v: %s", err, out)
	}
	// Start now, detached and without a console window: the supervisor outlives this process.
	cmd := exec.Command(exe, args...)
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func unregisterAutostart() error {
	if exe, err := os.Executable(); err == nil {
		// Kills every other ringbearer process with its children (supervisor, relay, MCP servers); never this one.
		exec.Command("taskkill", "/F", "/T", "/FI", "IMAGENAME eq "+filepath.Base(exe), "/FI", "PID ne "+strconv.Itoa(os.Getpid())).Run()
	}
	if registered, _ := autostartStatus(); registered {
		if out, err := exec.Command("reg", "delete", runKey, "/v", runValue, "/f").CombinedOutput(); err != nil {
			return fmt.Errorf("reg delete: %v: %s", err, out)
		}
	}
	return nil
}

func autostartStatus() (bool, string) {
	out, err := exec.Command("reg", "query", runKey, "/v", runValue).Output()
	if err != nil {
		return false, "no HKCU Run entry"
	}
	for _, l := range strings.Split(string(out), "\n") {
		if _, v, ok := strings.Cut(strings.TrimSpace(l), "REG_SZ"); ok {
			return true, "HKCU Run: " + strings.TrimSpace(v)
		}
	}
	return true, "HKCU Run entry"
}
