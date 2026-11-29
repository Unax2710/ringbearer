package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func registerAutostart(exe string, flags []string, logs string) error {
	p, err := unitPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	old, readErr := os.ReadFile(p) // to restore if the new unit fails: a working install must survive a failed re-install
	if err := os.WriteFile(p, []byte(unitFile(exe, append([]string{"run", "--supervise"}, flags...), os.Getenv("PATH"))), 0o644); err != nil {
		return err
	}
	// A unit that hit its start limit refuses `restart` until this clears it; not loaded yet is fine.
	systemctl("reset-failed", unitName)
	// enable then restart (not enable --now): a re-install must apply the new flags to a running unit.
	for _, a := range [][]string{{"daemon-reload"}, {"enable", unitName}, {"restart", unitName}} {
		if err := systemctl(a...); err != nil {
			if readErr == nil {
				os.WriteFile(p, old, 0o644)
			} else {
				systemctl("disable", unitName) // drops the default.target.wants link
				os.Remove(p)
			}
			systemctl("daemon-reload")
			return err
		}
	}
	fmt.Println("headless server? run `loginctl enable-linger $USER` so it starts without a login session.")
	return nil
}

func unregisterAutostart() error {
	p, err := unitPath()
	if err != nil {
		return err
	}
	if !fileExists(p) {
		return nil
	}
	systemctl("disable", "--now", unitName) // best effort: the unit file goes away anyway
	if err := os.Remove(p); err != nil {
		return err
	}
	systemctl("daemon-reload")
	return nil
}

func autostartStatus() (args []string, where string, ok bool) {
	p, err := unitPath()
	if err != nil {
		return nil, err.Error(), false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, "no unit file", false
	}
	for _, l := range strings.Split(string(raw), "\n") {
		if v, found := strings.CutPrefix(l, "ExecStart="); found {
			return splitUnitWords(v), p, true
		}
	}
	return nil, p + " (no ExecStart)", false
}

// restartAutostart restarts the unit, so the relay runs the new binary.
func restartAutostart([]string) error {
	systemctl("reset-failed", unitName) // as in registerAutostart: a unit that hit its start limit refuses `restart`
	return systemctl("restart", unitName)
}
