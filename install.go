package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func fatalIf(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer:", err)
		os.Exit(1)
	}
}

// resolvePaths picks the config and log locations. Legacy layout: a relay.json in the current
// directory wins (the first installs ran from their own folder, with no -config), and then logs
// default to ./logs. Otherwise both live under <user config dir>/ringbearer. Explicit flags always win.
func resolvePaths(cfgFlag, logFlag string) (cfg, logs string, err error) {
	legacy := false
	if cfgFlag == "" {
		if _, e := os.Stat("relay.json"); e == nil {
			cfgFlag, legacy = "relay.json", true
		} else {
			dir, e := os.UserConfigDir()
			if e != nil {
				return "", "", e
			}
			cfgFlag = filepath.Join(dir, "ringbearer", "relay.json")
		}
	}
	if logFlag == "" {
		if legacy {
			logFlag = "logs"
		} else {
			logFlag = filepath.Join(filepath.Dir(cfgFlag), "logs")
		}
	}
	if cfg, err = filepath.Abs(cfgFlag); err != nil {
		return
	}
	logs, err = filepath.Abs(logFlag)
	return
}

// ensureConfig creates a minimal valid config so a first run works out of the box.
func ensureConfig(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte("{\"mcpServers\":{}}\n"), 0o644); err != nil {
		return err
	}
	log.Printf("created empty config %s", path)
	return nil
}

// runArgs is the command line baked into the autostart registration (absolute paths).
func runArgs(addr, cfg, logs string) []string {
	return []string{"run", "-addr", addr, "-config", cfg, "-logs", logs}
}

func installCmd(addr, cfg, logs string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(logs, 0o755); err != nil {
		return err
	}
	if err := ensureConfig(cfg); err != nil {
		return err
	}
	if err := registerAutostart(exe, runArgs(addr, cfg, logs), logs); err != nil {
		return err
	}
	fmt.Printf("ringbearer installed and started for this user.\n  dashboard: http://%s/\n  config:    %s\n  logs:      %s\n", addr, cfg, logs)
	return nil
}

func uninstallCmd() error {
	if err := unregisterAutostart(); err != nil {
		return err
	}
	fmt.Println("ringbearer uninstalled.")
	return nil
}

func statusCmd(addr, cfg, logs string) {
	registered, detail := autostartStatus()
	running := false
	if resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://" + addr + "/admin/status"); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		running = resp.StatusCode == http.StatusOK
	}
	fmt.Printf("registered: %v (%s)\nrunning:    %v (http://%s/)\nconfig:     %s\nlogs:       %s\n", registered, detail, running, addr, cfg, logs)
	if registered && !running {
		fmt.Println("registered but not running: it starts at next login, or run `ringbearer install` to start it now.")
	}
}

// unitFile renders the systemd user unit.
func unitFile(exe string, args []string, path string) string {
	q := []string{unitQuote(exe)}
	for _, a := range args {
		q = append(q, unitQuote(a))
	}
	return "[Unit]\nDescription=ringbearer MCP relay\n\n[Service]\nExecStart=" + strings.Join(q, " ") +
		"\nRestart=always\nRestartSec=2\nEnvironment=" + unitQuote("PATH="+path) +
		"\n\n[Install]\nWantedBy=default.target\n"
}

// unitQuote quotes one systemd word; % and $ would otherwise be expanded by systemd.
func unitQuote(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(s)
	return `"` + s + `"`
}

// plistFile renders the launchd agent.
func plistFile(exe string, args []string, path, logs string) string {
	esc := func(s string) string {
		var e strings.Builder
		xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>io.github.ringbearer</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range append([]string{exe}, args...) {
		b.WriteString("\t\t<string>" + esc(a) + "</string>\n")
	}
	lg := esc(filepath.Join(logs, "launchd.log"))
	b.WriteString("\t</array>\n\t<key>RunAtLoad</key><true/>\n\t<key>KeepAlive</key><true/>\n")
	b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict><key>PATH</key><string>" + esc(path) + "</string></dict>\n")
	b.WriteString("\t<key>StandardOutPath</key><string>" + lg + "</string>\n")
	b.WriteString("\t<key>StandardErrorPath</key><string>" + lg + "</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// runCommandLine renders the Windows Run key value: the exe plus its arguments, quoted if needed.
// shortcut: no handling of a backslash right before a closing quote; paths come from filepath.Abs, so only a drive root could hit it.
func runCommandLine(exe string, args []string) string {
	parts := []string{}
	for _, s := range append([]string{exe}, args...) {
		if s == "" || strings.ContainsAny(s, " \t\"") {
			s = `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}
