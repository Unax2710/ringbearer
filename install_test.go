package main

import (
	"strings"
	"testing"
)

const (
	tExe  = `/opt/my apps/ring bearer`
	tPath = `/usr/bin:/opt/a&b`
)

var tArgs = []string{"run", "-config", "/home/u/my dir/a&b.json", "-logs", "/home/u/logs"}

func TestUnitFile(t *testing.T) {
	u := unitFile(tExe, tArgs, tPath)
	for _, want := range []string{
		`ExecStart="/opt/my apps/ring bearer" "run" "-config" "/home/u/my dir/a&b.json" "-logs" "/home/u/logs"`,
		`Environment="PATH=/usr/bin:/opt/a&b"`,
		"Restart=always", "RestartSec=2", "WantedBy=default.target",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q:\n%s", want, u)
		}
	}
	if q := unitQuote(`a"b\c%d$e`); q != `"a\"b\\c%%d$$e"` {
		t.Errorf("unitQuote = %s", q)
	}
}

func TestPlistFile(t *testing.T) {
	p := plistFile(tExe, tArgs, tPath, "/home/u/logs")
	for _, want := range []string{
		"<string>/opt/my apps/ring bearer</string>",
		"<string>/home/u/my dir/a&amp;b.json</string>",
		"<key>PATH</key><string>/usr/bin:/opt/a&amp;b</string>",
		"<key>RunAtLoad</key><true/>", "<key>KeepAlive</key><true/>",
		"<key>StandardErrorPath</key><string>", "io.github.ringbearer",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "a&b") {
		t.Error("unescaped & in plist")
	}
}

func TestRunCommandLine(t *testing.T) {
	got := runCommandLine(`C:\Program Files\ringbearer\ringbearer.exe`, []string{"run", "--supervise", "-config", `C:\Users\a&b\my dir\relay.json`})
	want := `"C:\Program Files\ringbearer\ringbearer.exe" run --supervise -config "C:\Users\a&b\my dir\relay.json"`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
