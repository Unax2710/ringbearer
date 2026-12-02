package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
		"Restart=on-failure", "RestartSec=5", "StartLimitIntervalSec=300", "StartLimitBurst=5", "WantedBy=default.target",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q:\n%s", want, u)
		}
	}
	if q := unitQuote(`a"b\c%d$e`, true); q != `"a\"b\\c%%d$$e"` {
		t.Errorf("unitQuote = %s", q)
	}
}

func TestRunCommandLine(t *testing.T) {
	got := runCommandLine(`C:\Program Files\ringbearer\ringbearer.exe`, []string{"run", "--supervise", "-config", `C:\Users\a&b\my dir\relay.json`})
	want := `"C:\Program Files\ringbearer\ringbearer.exe" run --supervise -config "C:\Users\a&b\my dir\relay.json"`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestUnitRoundTrip(t *testing.T) {
	want := append([]string{tExe}, tArgs...)
	want[2] = `/home/u/we"ird%$ dir`
	u := unitFile(want[0], want[1:], tPath)
	line := u[strings.Index(u, "ExecStart=")+len("ExecStart="):]
	if got := splitUnitWords(strings.SplitN(line, "\n", 2)[0]); !slices.Equal(got, want) {
		t.Errorf("unit: got %q want %q", got, want)
	}
	// $ is not expanded in Environment=, so it must not be doubled there.
	if !strings.Contains(unitFile(tExe, nil, "/a$b"), `Environment="PATH=/a$b"`) {
		t.Error("$ escaped in Environment=")
	}
}

func TestRunCommandLineQuote(t *testing.T) {
	want := []string{`C:\Program Files\x.exe`, "run", `say "hi" now`, ""}
	line := runCommandLine(want[0], want[1:])
	if !strings.Contains(line, `"say \"hi\" now"`) {
		t.Errorf("quote not escaped: %s", line)
	}
	if got := splitCommandLine(line); !slices.Equal(got, want) {
		t.Errorf("round trip: got %q want %q", got, want)
	}
}

func TestParseArgs(t *testing.T) {
	for _, c := range []struct {
		args []string
		cmd  string
		bad  bool
	}{
		{nil, "run", false},
		{[]string{"-addr", "127.0.0.1:1"}, "run", false},
		{[]string{"install", "-config", "x.json"}, "install", false},
		{[]string{"stauts"}, "run", true},
		{[]string{"status", "extra"}, "status", true},
		{[]string{"run", "-nope"}, "run", true},
	} {
		cmd, _, err := parseArgs(c.args)
		if cmd != c.cmd || (err != nil) != c.bad {
			t.Errorf("%v: cmd=%s err=%v", c.args, cmd, err)
		}
	}
	// -watch=true / --supervise=true are the same flag; the child never sees them.
	for _, a := range []string{"-watch=true", "--supervise=true", "-watch", "-supervise"} {
		_, o, err := parseArgs([]string{a})
		if err != nil || !o.supervise {
			t.Errorf("%s: %v %v", a, o, err)
		}
	}
	child := append([]string{"run"}, flagArgs(options{addr: "127.0.0.1:1"}, "/c.json", "/l")...)
	if !reflect.DeepEqual(child, []string{"run", "-addr", "127.0.0.1:1", "-config", "/c.json", "-logs", "/l"}) {
		t.Errorf("child args %q", child)
	}
	// Security flags survive the round trip through the registered command line; the token value never appears.
	t.Setenv("MY_TOK", "s3cr3t")
	for _, tok := range [][]string{{"-token-env", "MY_TOK"}, {"-token-file", "/t.txt"}} {
		_, o, err := parseArgs(append([]string{"-addr", "0.0.0.0:1", "-allow-host", "a.example", "-allow-host", "b.example", "-tls-cert", "/c.pem", "-tls-key", "/k.pem", "-read-only-config", "-sync-claude"}, tok...))
		if err != nil {
			t.Fatal(err)
		}
		args := flagArgs(o, "/c.json", "/l")
		o.config, o.logs = "/c.json", "/l"
		if _, back, err := parseArgs(args); err != nil || !reflect.DeepEqual(back, o) || slices.Contains(args, "s3cr3t") {
			t.Errorf("round trip: %q -> %+v %v", args, back, err)
		}
	}
	for _, bad := range [][]string{
		{"-token-file", "/t.txt", "-token-env", "X"},
		{"-allow-host", ""}, {"-allow-host", ":443"}, {"-allow-host", "0.0.0.0"}, {"-allow-host", "[::]:1"},
	} {
		if _, _, err := parseArgs(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// -history-days reaches the registered command line only when it is not the default.
func TestHistoryDaysFlag(t *testing.T) {
	if _, o, err := parseArgs(nil); err != nil || o.historyDays != defaultHistoryDays {
		t.Fatalf("default: %d %v", o.historyDays, err)
	}
	if _, o, _ := parseArgs(nil); slices.Contains(flagArgs(o, "/c.json", "/l"), "-history-days") {
		t.Errorf("default written to the command line: %q", flagArgs(o, "/c.json", "/l"))
	}
	_, o, err := parseArgs([]string{"-history-days", "10"})
	if err != nil || o.historyDays != 10 {
		t.Fatalf("-history-days 10: %d %v", o.historyDays, err)
	}
	args := flagArgs(o, "/c.json", "/l")
	if _, back, err := parseArgs(args); err != nil || back.historyDays != 10 || !slices.Contains(args, "-history-days") {
		t.Errorf("round trip: %q -> %d %v", args, back.historyDays, err)
	}
	for _, bad := range []string{"0", "-1", "x"} {
		if _, _, err := parseArgs([]string{"-history-days", bad}); err == nil {
			t.Errorf("-history-days %s accepted", bad)
		}
	}
}

func TestResolvePaths(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	cfgDir, _ := os.UserConfigDir()
	cacheDir, _ := os.UserCacheDir()

	exeDir := t.TempDir()
	cfg, logs, isDef, err := resolvePaths("", "", exeDir)
	if err != nil || !isDef || cfg != filepath.Join(cfgDir, "ringbearer", "relay.json") || logs != filepath.Join(cacheDir, "ringbearer", "logs") {
		t.Errorf("default: %s %s %v %v", cfg, logs, isDef, err)
	}
	os.WriteFile(filepath.Join(exeDir, "relay.json"), []byte("{}"), 0o644)
	cfg, logs, isDef, _ = resolvePaths("", "", exeDir)
	if isDef || cfg != filepath.Join(exeDir, "relay.json") || logs != filepath.Join(exeDir, "logs") {
		t.Errorf("exe-adjacent: %s %s %v", cfg, logs, isDef)
	}
	explicit := filepath.Join(t.TempDir(), "x.json")
	cfg, logs, isDef, _ = resolvePaths(explicit, "", exeDir)
	if isDef || cfg != explicit || logs != filepath.Join(cacheDir, "ringbearer", "logs") {
		t.Errorf("explicit: %s %s %v", cfg, logs, isDef)
	}
	if ensureConfig(explicit, false) == nil {
		t.Error("explicit missing config accepted")
	}
	def := filepath.Join(t.TempDir(), "sub", "relay.json")
	if err := ensureConfig(def, true); err != nil || !fileExists(def) {
		t.Errorf("default config not created: %v", err)
	}
}

func TestRegisteredCommand(t *testing.T) {
	if _, ok := logsFromArgs(nil); ok {
		t.Error("empty command accepted")
	}
	logs := filepath.Join(t.TempDir(), "my logs")
	got, ok := logsFromArgs(append([]string{"/x/ringbearer", "run", "--supervise"}, flagArgs(options{addr: "127.0.0.1:1"}, "/c.json", logs)...))
	if !ok || got != logs {
		t.Errorf("logs = %q %v, want %q", got, ok, logs)
	}
	if pidFile(logs) != filepath.Join(logs, "supervisor.pid") {
		t.Error("pid file not in logs dir")
	}
}

func TestTaskXML(t *testing.T) {
	exe := `C:\Program Files\ring bearer\ringbearer.exe`
	args := []string{"run", "--supervise", "-config", `C:\Users\a&b\my dir\relay.json`, "-allow-host", `x<y"z`}
	x := taskXML(exe, args, `DOM\a&b`)
	for _, want := range []string{
		`<UserId>DOM\a&amp;b</UserId>`, "<LogonType>InteractiveToken</LogonType>", "<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>",
		"<MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>", "<Priority>5</Priority>",
		"<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>",
	} {
		if !strings.Contains(x, want) {
			t.Errorf("task lacks %q:\n%s", want, x)
		}
	}
	if strings.Contains(x, "RestartOnFailure") {
		t.Error("RestartOnFailure would retry a quarantined exe every minute")
	}
	if got, disabled := parseTaskXML(x); !reflect.DeepEqual(got, append([]string{exe}, args...)) || disabled {
		t.Errorf("read back %q, disabled %v", got, disabled)
	}
	off := strings.Replace(x, "<Settings>", "<Settings><Enabled>false</Enabled>", 1) // as Task Scheduler exports a disabled task
	if _, disabled := parseTaskXML(off); !disabled {
		t.Error("a disabled task must read as disabled")
	}
	if got, _ := parseTaskXML("ERROR: The system cannot find the file specified."); got != nil {
		t.Errorf("got %q from an error message", got)
	}
}
