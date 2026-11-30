package main

import (
	"crypto/tls"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const defaultAddr = "127.0.0.1:8802"

func fatalIf(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer:", err)
		os.Exit(1)
	}
}

type options struct {
	addr, config, logs string // addr defaults to defaultAddr, the others are "" when absent
	supervise          bool
	allowHosts         []string
	tokenEnv           string // name of the variable holding the token, never the token itself; "" = defaultTokenEnv
	tokenFile          string
	tlsCert, tlsKey    string
	readOnlyConfig     bool
	syncClaude         bool
}

// parseArgs splits "<subcommand> [flags]". Bare "[flags]" means run (backward compat).
// Leftover arguments are an error: a typo like "stauts" must not start the relay.
func parseArgs(args []string) (cmd string, o options, err error) {
	cmd = "run"
	if len(args) > 0 {
		switch args[0] {
		case "run", "install", "uninstall", "status":
			cmd, args = args[0], args[1:]
		}
	}
	var buf strings.Builder
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(&buf)
	fs.StringVar(&o.addr, "addr", defaultAddr, "listen address")
	fs.StringVar(&o.config, "config", "", "configuration, mcpServers format (default: relay.json next to the executable if it exists, else <user config dir>/ringbearer/relay.json)")
	fs.StringVar(&o.logs, "logs", "", "log directory (default: logs next to the executable in that layout, else <user cache dir>/ringbearer/logs)")
	fs.BoolVar(&o.supervise, "supervise", false, "supervise the relay and restart it within ~1 s if it crashes (not if another program stops it)")
	fs.BoolVar(&o.supervise, "watch", false, "alias of -supervise")
	fs.Func("allow-host", "extra host name accepted in Host/Origin headers, e.g. the public name behind a reverse proxy (repeatable; requires a token)", func(v string) error {
		// An empty entry would match a missing Host (HTTP/1.0) and Origin "null" or file://.
		if h := hostname(v); isWildcard(h) {
			return fmt.Errorf("a host name is required, got %q", v)
		}
		o.allowHosts = append(o.allowHosts, v)
		return nil
	})
	fs.StringVar(&o.tokenFile, "token-file", "", "file holding the access token (chmod 600 on Unix); every request except the dashboard page then needs \"Authorization: Bearer <token>\"")
	fs.StringVar(&o.tokenEnv, "token-env", "", "environment variable holding the access token, for ad-hoc runs (default "+defaultTokenEnv+" when -token-file is absent); the relay removes it from the MCP servers' environment")
	fs.StringVar(&o.tlsCert, "tls-cert", "", "TLS certificate file (with -tls-key): serve HTTPS")
	fs.StringVar(&o.tlsKey, "tls-key", "", "TLS private key file (with -tls-cert)")
	fs.BoolVar(&o.readOnlyConfig, "read-only-config", false, "forbid adding, editing and removing servers from the dashboard")
	fs.BoolVar(&o.syncClaude, "sync-claude", false, "mirror disabled servers into Claude Code's deniedMcpServers (user settings.json), so they are hidden in every project")
	err = fs.Parse(args)
	if err == nil && fs.NArg() > 0 {
		fmt.Fprintf(&buf, "unexpected argument %q\n", fs.Arg(0))
		err = errors.New("bad arguments")
	}
	if err == nil && o.tokenFile != "" && o.tokenEnv != "" {
		buf.WriteString("-token-file and -token-env are exclusive\n")
		err = errors.New("bad arguments")
	}
	if err != nil {
		buf.WriteString("usage: ringbearer [run|install|uninstall|status] [flags]\n" +
			"       ringbearer connect claude|codex|desktop | import desktop | bridge <server> | update | version\n")
		fs.PrintDefaults()
		err = errors.New(strings.TrimRight(buf.String(), "\n"))
	}
	return
}

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Dir(exe)
}

// resolvePaths picks the config and log locations. Legacy layout: a relay.json next to the executable
// wins (the first installs ran from their own folder, with no -config) and logs default to its ./logs.
// Otherwise config is <user config dir>/ringbearer/relay.json and logs <user cache dir>/ringbearer/logs
// (non-roaming on Windows). Explicit flags always win. isDefaultCfg: no -config given and no legacy file.
func resolvePaths(cfgFlag, logFlag, exeDir string) (cfg, logs string, isDefaultCfg bool, err error) {
	adjacent := false
	if cfgFlag == "" {
		if legacy := filepath.Join(exeDir, "relay.json"); exeDir != "" && fileExists(legacy) {
			cfgFlag, adjacent = legacy, true
		} else {
			dir, e := os.UserConfigDir()
			if e != nil {
				return "", "", false, e
			}
			cfgFlag, isDefaultCfg = filepath.Join(dir, "ringbearer", "relay.json"), true
		}
	}
	if logFlag == "" {
		if adjacent {
			logFlag = filepath.Join(exeDir, "logs")
		} else {
			dir, e := os.UserCacheDir()
			if e != nil {
				return "", "", false, e
			}
			logFlag = filepath.Join(dir, "ringbearer", "logs")
		}
	}
	if cfg, err = filepath.Abs(cfgFlag); err != nil {
		return
	}
	logs, err = filepath.Abs(logFlag)
	return
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// ensureConfig creates a minimal valid config, but only for the default path:
// a typo in an explicit -config must not silently start an empty relay.
func ensureConfig(path string, isDefault bool) error {
	if fileExists(path) {
		return nil
	}
	if !isDefault {
		return fmt.Errorf("config %s does not exist", path)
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

// pidFile lives in the logs dir: one per instance, so a manual dev supervisor never shadows the installed one.
func pidFile(logs string) string { return filepath.Join(logs, "supervisor.pid") }

func writePID(logs string) error {
	return os.WriteFile(pidFile(logs), []byte(strconv.Itoa(os.Getpid())), 0o644)
}

// logsFromArgs returns the logs dir of a registered command, which is where its supervisor.pid is.
func logsFromArgs(args []string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	_, o, err := parseArgs(args[1:])
	if err != nil {
		return "", false
	}
	_, logs, _, err := resolvePaths(o.config, o.logs, exeDir())
	return logs, err == nil
}

// flagArgs is the flag part of the command line baked into the registration (absolute paths).
// The token is never part of it, only its file or the name of its variable.
func flagArgs(o options, cfg, logs string) []string {
	a := []string{"-addr", o.addr, "-config", cfg, "-logs", logs}
	for _, h := range o.allowHosts {
		a = append(a, "-allow-host", h)
	}
	if o.tokenFile != "" {
		a = append(a, "-token-file", o.tokenFile)
	}
	if o.tokenEnv != "" {
		a = append(a, "-token-env", o.tokenEnv)
	}
	if o.tlsCert != "" {
		a = append(a, "-tls-cert", o.tlsCert, "-tls-key", o.tlsKey)
	}
	if o.readOnlyConfig {
		a = append(a, "-read-only-config")
	}
	if o.syncClaude {
		a = append(a, "-sync-claude")
	}
	return a
}

func installCmd(o options, cfg, logs string, isDefaultCfg bool) error {
	if o.tokenFile == "" && exposed(o) {
		// Shell variables reach neither the scheduled task (without setx), nor systemd or launchd: the relay would refuse to start.
		return fmt.Errorf("a relay reachable beyond this machine needs -token-file <path> once installed: an environment variable does not reach the service")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(logs, 0o755); err != nil {
		return err
	}
	if err := ensureConfig(cfg, isDefaultCfg); err != nil {
		return err
	}
	if err := registerAutostart(exe, flagArgs(o, cfg, logs), logs); err != nil {
		return err
	}
	if ok, seen := waitVersion(o, version, 5*time.Second); !ok {
		return fmt.Errorf("registered, but version %s does not answer on %s/admin/status after 5 s (%s: port already taken? bad config?); see watch.log and relay.log in %s", version, baseURL(o), seen, logs)
	}
	fmt.Printf("ringbearer installed and started for this user.\n  dashboard: %s/\n  config:    %s\n  logs:      %s\n", baseURL(o), cfg, logs)
	warnTokenEnv(o)
	return nil
}

// warnTokenEnv: systemd and launchd do not get this shell's variables. The scheduled task gets the user's
// persistent ones (setx), as of its start. Only a relay that answers 200 without a token runs without one
// (401: it got the token, whichever way; 0: unknown, say nothing).
func warnTokenEnv(o options) {
	name := tokenEnvName(o)
	if o.tokenFile != "" || os.Getenv(name) == "" || probe(o) != http.StatusOK {
		return
	}
	fix := "Put it in a file and install again with -token-file <path>."
	if runtime.GOOS == "windows" {
		fix = fmt.Sprintf("Set it for your user (setx %s <token>), sign out and in, and install again; or use -token-file <path>.", name)
	}
	fmt.Printf("warning: %s is set in this shell, but the service did not get it and runs without a token.\n%s\n", name, fix)
}

// baseURL is the relay's URL from this machine: a wildcard listen address is reached on loopback.
func baseURL(o options) string {
	host, port, _ := net.SplitHostPort(o.addr)
	if isWildcard(host) {
		host = "127.0.0.1"
	}
	scheme := "http"
	if o.tlsCert != "" {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// The probe never sends the token, so skipping certificate checks (self-signed is expected) leaks nothing.
var probeClient = &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}

// probe returns the HTTP status of the admin API, 0 if nothing answers.
func probe(o options) int {
	c, _ := probeVersion(o)
	return c
}

// probeVersion also returns the answer's Ringbearer-Version header: "" from another program on the port (or a relay
// older than 0.1.0-rc2). Anyone can send that header: it avoids mistaking another program for ringbearer, it proves nothing.
func probeVersion(o options) (int, string) {
	resp, err := probeClient.Get(baseURL(o) + "/admin/status")
	if err != nil {
		return 0, ""
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get(versionHeader)
}

// answers reports whether a ringbearer admin API responds; 401 is a relay that requires a token.
func answers(o options) bool {
	c := probe(o)
	return c == http.StatusOK || c == http.StatusUnauthorized
}

func waitReady(o options, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		if answers(o) {
			return true
		}
	}
	return false
}

// waitVersion waits until the admin API answers (200, or 401 when it wants a token) with version ver in its
// Ringbearer-Version header: an older relay still holding the port does not count. seen describes the last answer.
func waitVersion(o options, ver string, d time.Duration) (ok bool, seen string) {
	seen = "nothing answers"
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		c, v := probeVersion(o)
		if (c == http.StatusOK || c == http.StatusUnauthorized) && v == ver {
			return true, ""
		}
		if c != 0 {
			seen = fmt.Sprintf("HTTP %d, version %q", c, v)
		}
	}
	return false, seen
}

func uninstallCmd() error {
	if err := unregisterAutostart(); err != nil {
		return err
	}
	fmt.Println("ringbearer uninstalled.")
	return nil
}

// statusCmd returns the exit code: non-zero when not registered or not running.
func statusCmd(o options) int {
	args, where, registered := autostartStatus()
	if registered && len(args) > 0 {
		// Use what is actually registered, unless the user overrides it with flags.
		if _, ro, err := parseArgs(args[1:]); err == nil {
			if o.addr == defaultAddr {
				o.addr = ro.addr
			}
			if o.config == "" {
				o.config = ro.config
			}
			if o.logs == "" {
				o.logs = ro.logs
			}
			if o.tlsCert == "" {
				o.tlsCert, o.tlsKey = ro.tlsCert, ro.tlsKey
			}
		}
	}
	cfg, logs, _, err := resolvePaths(o.config, o.logs, exeDir())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	running := waitReady(o, 2*time.Second)
	fmt.Printf("registered: %v (%s)\n", registered, where)
	if registered && len(args) > 0 {
		fmt.Printf("command:    %s\n", runCommandLine(args[0], args[1:]))
	}
	fmt.Printf("running:    %v (%s/)\nconfig:     %s\nlogs:       %s\n", running, baseURL(o), cfg, logs)
	switch {
	case !registered:
		return 1
	case !running:
		fmt.Println("registered but not running: it starts at next logon; run `ringbearer install` to start it now.")
		return 1
	}
	return 0
}

// unitFile renders the systemd user unit. It runs the supervisor (run --supervise), which restarts a crashed relay
// with its own backoff; systemd only restarts a supervisor that died (not one that exited with code 0 because
// another program stopped the relay), at most 5 times in 5 min, then gives up
// (an exe that security software keeps killing must not be retried forever).
// shortcut: only PATH is captured (here and in the plist); variables set in .bashrc/.zshrc don't reach the servers;
// put them in the server's "env" in relay.json, or capture the login shell environment if this hurts.
func unitFile(exe string, args []string, path string) string {
	q := []string{unitQuote(exe, true)}
	for _, a := range args {
		q = append(q, unitQuote(a, true))
	}
	return "[Unit]\nDescription=ringbearer MCP relay\nStartLimitIntervalSec=300\nStartLimitBurst=5\n\n[Service]\nExecStart=" + strings.Join(q, " ") +
		"\nRestart=on-failure\nRestartSec=5\nEnvironment=" + unitQuote("PATH="+path, false) +
		"\n\n[Install]\nWantedBy=default.target\n"
}

// unitQuote quotes one systemd word; % is expanded everywhere, $ only in ExecStart.
func unitQuote(s string, execStart bool) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(s)
	if execStart {
		s = strings.ReplaceAll(s, "$", "$$")
	}
	return `"` + s + `"`
}

// splitUnitWords reads back the quoted words of an ExecStart= value written by unitFile.
func splitUnitWords(s string) []string {
	var out []string
	for s = strings.TrimLeft(s, " "); strings.HasPrefix(s, `"`); s = strings.TrimLeft(s, " ") {
		var w strings.Builder
		i := 1
		for ; i < len(s) && s[i] != '"'; i++ {
			if s[i] == '\\' || ((s[i] == '%' || s[i] == '$') && i+1 < len(s) && s[i+1] == s[i]) {
				i++
			}
			if i < len(s) {
				w.WriteByte(s[i])
			}
		}
		out = append(out, w.String())
		s = s[min(i+1, len(s)):]
	}
	return out
}

func xmlEscape(s string) string {
	var e strings.Builder
	xml.EscapeText(&e, []byte(s))
	return e.String()
}

// plistFile renders the launchd agent. It runs the supervisor (run --supervise), which restarts a crashed relay with
// its own backoff; KeepAlive only restarts a supervisor that died, throttled by launchd to once per 10 s, not one that
// exited with code 0 because another program stopped the relay.
func plistFile(exe string, args []string, path string) string {
	esc := xmlEscape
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
	b.WriteString("\t</array>\n\t<key>RunAtLoad</key><true/>\n\t<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>\n")
	b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict><key>PATH</key><string>" + esc(path) + "</string></dict>\n")
	// No StandardOut/ErrorPath: the relay writes its own rotated relay.log; a launchd copy would grow forever.
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// plistArgs reads back ProgramArguments from a plist written by plistFile.
func plistArgs(p string) []string {
	_, rest, _ := strings.Cut(p, "<array>")
	rest, _, _ = strings.Cut(rest, "</array>")
	var out []string
	for _, f := range strings.Split(rest, "<string>")[1:] {
		v, _, _ := strings.Cut(f, "</string>")
		var u string
		xml.Unmarshal([]byte("<s>"+v+"</s>"), &u)
		out = append(out, u)
	}
	return out
}

const taskWhere = "scheduled task ringbearer"

// taskXML renders the Windows scheduled task, the counterpart of the systemd unit and the launchd agent:
// at logon of user (a SID), in their session, never stopped for running long or on battery, one instance at a time.
// No RestartOnFailure: it does not fire when the supervisor is killed, only when the exe fails to start, where
// retrying every minute (a quarantined exe) would only multiply security alerts.
// Priority 5 is normal; the default 7 would run the relay and every MCP server below normal.
func taskXML(exe string, args []string, user string) string {
	u := xmlEscape(user)
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>ringbearer MCP relay</Description></RegistrationInfo>
  <Triggers><LogonTrigger><Enabled>true</Enabled><UserId>` + u + `</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Author"><UserId>` + u + `</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>5</Priority>
  </Settings>
  <Actions Context="Author"><Exec><Command>` + xmlEscape(runCommandLine(exe, nil)) + `</Command><Arguments>` + xmlEscape(runCommandLine(args[0], args[1:])) + `</Arguments></Exec></Actions>
</Task>
`
}

// parseTaskXML reads back the command line (exe, then its arguments; nil if absent) and the disabled state
// from `schtasks /Query /XML`.
func parseTaskXML(s string) (args []string, disabled bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "\ufeff")
	if strings.HasPrefix(s, "<?xml") {
		_, s, _ = strings.Cut(s, "?>") // declares UTF-16, which encoding/xml refuses; s is already decoded
	}
	var t struct {
		Exec    struct{ Command, Arguments string } `xml:"Actions>Exec"`
		Enabled string                              `xml:"Settings>Enabled"` // absent means enabled
	}
	if xml.Unmarshal([]byte(s), &t) != nil || t.Exec.Command == "" {
		return nil, false
	}
	return append([]string{strings.Trim(t.Exec.Command, `"`)}, splitCommandLine(t.Exec.Arguments)...), strings.TrimSpace(t.Enabled) == "false"
}

// runCommandLine renders a Windows command line (scheduled task, older Run key value): the exe plus its arguments, quoted if needed.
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

// splitCommandLine is the inverse of runCommandLine.
func splitCommandLine(s string) []string {
	var out []string
	var cur strings.Builder
	inWord, quoted := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && quoted && i+1 < len(s) && s[i+1] == '"':
			cur.WriteByte('"')
			i++
		case c == '"':
			quoted, inWord = !quoted, true
		case (c == ' ' || c == '\t') && !quoted:
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}
