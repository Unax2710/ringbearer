package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

const agentLabel = "io.github.ringbearer"

func plistPath() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", agentLabel+".plist"), err
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func registerAutostart(exe string, flags []string, logs string) error {
	return loadAgent(exe, append([]string{"run", "--supervise"}, flags...))
}

// loadAgent writes the plist for this command line and (re)loads it, which starts it (RunAtLoad).
func loadAgent(exe string, args []string) error {
	p, err := plistPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(plistFile(exe, args, os.Getenv("PATH"))), 0o644); err != nil {
		return err
	}
	exec.Command("launchctl", "bootout", domain()+"/"+agentLabel).Run() // not loaded yet is fine
	// bootout is asynchronous: bootstrap right after it can fail with an I/O error, hence one retry.
	out, err := exec.Command("launchctl", "bootstrap", domain(), p).CombinedOutput()
	if err != nil {
		time.Sleep(time.Second)
		out, err = exec.Command("launchctl", "bootstrap", domain(), p).CombinedOutput()
	}
	if err != nil {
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

func autostartStatus() (args []string, where string, ok bool) {
	p, err := plistPath()
	if err != nil {
		return nil, err.Error(), false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, "no launch agent", false
	}
	return plistArgs(string(raw)), p, true
}

// restartAutostart rewrites the agent with its registered command line, then reloads it, so the relay runs the
// new binary under the current launchd settings (a plist from 0.1 kept KeepAlive true, which restarts a relay
// that another program stopped).
func restartAutostart(reg []string) error {
	return loadAgent(reg[0], reg[1:])
}
