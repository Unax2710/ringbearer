//go:build !windows && !linux

package main

import "errors"

// shortcut: no autostart on other OSes (BSDs...); add an rc.d script if someone asks.
var errNoAutostart = errors.New("install is only supported on Windows and Linux (systemd); run `ringbearer run` from your own service manager")

func registerAutostart(exe string, flags []string, logs string) error { return errNoAutostart }

func unregisterAutostart() error { return errNoAutostart }

func autostartStatus() (args []string, where string, ok bool) { return nil, "", false }

func restartAutostart([]string) error { return errNoAutostart }
