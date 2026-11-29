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
	p, err := plistPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(plistFile(exe, append([]string{"run", "--supervise"}, flags...), os.Getenv("PATH"))), 0o644); err != nil {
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

// restartAutostart restarts the agent (-k kills the running one first), so the relay runs the new binary.
func restartAutostart([]string) error {
	if out, err := exec.Command("launchctl", "kickstart", "-k", domain()+"/"+agentLabel).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl kickstart: %v: %s", err, out)
	}
	return nil
}
