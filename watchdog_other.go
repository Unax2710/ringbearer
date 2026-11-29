//go:build !windows

package main

// systemd and launchd restart the supervised process themselves: no watchdog outside Windows.
func guardSupervisor(logDir, exe string, supArgs []string) bool { return true }

func watchdogCmd([]string) int { return 2 }
