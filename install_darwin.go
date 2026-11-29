package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

const agentLabel = "io.github.ringbearer"

func plistPath() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", agentLabel+".plist"), err
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func registerAutostart(exe string, args []string, logs string) error {
	p, err := plistPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(plistFile(exe, args, os.Getenv("PATH"), logs)), 0o644); err != nil {
		return err
	}
	exec.Command("launchctl", "bootout", domain()+"/"+agentLabel).Run() // not loaded yet is fine
	if out, err := exec.Command("launchctl", "bootstrap", domain(), p).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
	}
	return nil
}

func unregisterAutostart() error {
	p, err := plistPath()
	if err != nil {
		return err
	}
	exec.Command("launchctl", "bootout", domain()+"/"+agentLabel).Run()
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func autostartStatus() (bool, string) {
	p, err := plistPath()
	if err != nil {
		return false, err.Error()
	}
	if _, err := os.Stat(p); err != nil {
		return false, "no launch agent"
	}
	return true, p
}
