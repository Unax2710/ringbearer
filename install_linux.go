package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const unitName = "ringbearer.service"

func unitPath() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".config", "systemd", "user", unitName), err
}

func systemctl(args ...string) error {
	if out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl --user %v: %v: %s\nsystemd user services are unavailable here (WSL without systemd, container?). Run `ringbearer run --supervise` from your session startup instead", args, err, out)
	}
	return nil
}

func registerAutostart(exe string, args []string, logs string) error {
	p, err := unitPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(unitFile(exe, args, os.Getenv("PATH"))), 0o644); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	if err := systemctl("enable", "--now", unitName); err != nil {
		return err
	}
	fmt.Println("headless server? run `loginctl enable-linger $USER` so it starts without a login session.")
	return nil
}

func unregisterAutostart() error {
	p, err := unitPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(p); err != nil {
		return nil
	}
	systemctl("disable", "--now", unitName) // best effort: the unit file goes away anyway
	if err := os.Remove(p); err != nil {
		return err
	}
	systemctl("daemon-reload")
	return nil
}

func autostartStatus() (bool, string) {
	p, err := unitPath()
	if err != nil {
		return false, err.Error()
	}
	if _, err := os.Stat(p); err != nil {
		return false, "no unit file"
	}
	return true, p
}
