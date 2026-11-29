package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// version is set at release time: -ldflags "-X main.version=1.2.3".
var version = "dev"

// tokenEnvVar is the env var clients read the bearer token from: the token value is never written anywhere.
const tokenEnvVar = "RINGBEARER_TOKEN"

// relayInfo is what connect needs to know about the relay.
type relayInfo struct {
	names []string // enabled servers, sorted
	base  string   // scheme://host:port
	token bool     // a token is configured on the relay command
}

// flagValue reads "-name v", "--name v" or "-name=v" from a registered command line.
// It does not use parseArgs: flags unknown to this build (token, TLS) must not make connect fail.
func flagValue(args []string, name string) (string, bool) {
	for i, a := range args {
		a = strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")
		if a == name && i+1 < len(args) {
			return args[i+1], true
		}
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v, true
		}
	}
	return "", false
}

// baseURL turns the listen address into a URL clients can reach (wildcards become loopback).
func baseURL(addr string, tls bool) string {
	scheme := "http"
	if tls {
		scheme = "https"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return scheme + "://" + addr
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func loadRelayInfo() (relayInfo, error) {
	var rargs []string
	if args, _, ok := autostartStatus(); ok && len(args) > 0 {
		rargs = args[1:]
	}
	addr, ok := flagValue(rargs, "addr")
	if !ok {
		addr = defaultAddr
	}
	cfgFlag, _ := flagValue(rargs, "config")
	logsFlag, _ := flagValue(rargs, "logs")
	cfg, _, _, err := resolvePaths(cfgFlag, logsFlag, exeDir())
	if err != nil {
		return relayInfo{}, err
	}
	defs, err := readConfig(cfg)
	if err != nil {
		return relayInfo{}, err
	}
	var ri relayInfo
	for n := range defs {
		ri.names = append(ri.names, n)
	}
	sort.Strings(ri.names)
	_, tls := flagValue(rargs, "tls-cert")
	_, f := flagValue(rargs, "token-file")
	_, e := flagValue(rargs, "token-env")
	ri.base, ri.token = baseURL(addr, tls), f || e
	return ri, nil
}

func (r relayInfo) url(name string) string { return r.base + "/servers/" + name + "/mcp" }

// connectCmd returns the exit code.
func connectCmd(args []string) int {
	if len(args) == 0 || (args[0] != "claude" && args[0] != "codex") {
		fmt.Fprintln(os.Stderr, "usage: ringbearer connect claude|codex [-only a,b] [-remove] [-dry-run]")
		return 2
	}
	target := args[0]
	fs := flag.NewFlagSet("connect "+target, flag.ContinueOnError)
	only := fs.String("only", "", "comma-separated subset of servers")
	remove := fs.Bool("remove", false, "unregister the entries instead of registering them")
	dry := fs.Bool("dry-run", false, "print what would be done")
	if fs.Parse(args[1:]) != nil {
		return 2
	}
	ri, err := loadRelayInfo()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer:", err)
		return 1
	}
	if *only != "" {
		names := strings.Split(*only, ",")
		for _, n := range names {
			// -remove accepts names no longer in the config: that is the point of removing them.
			if !*remove && !contains(ri.names, n) {
				fmt.Fprintf(os.Stderr, "ringbearer: unknown or disabled server %q (have: %s)\n", n, strings.Join(ri.names, ", "))
				return 1
			}
		}
		ri.names = names
	}
	if target == "claude" {
		return connectClaude(ri, *remove, *dry)
	}
	return connectCodex(ri, *remove, *dry)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func claudeRemoveArgs(name string) []string { return []string{"mcp", "remove", "-s", "user", name} }

// claudeAddArgs puts --header last: it is variadic in the claude CLI and would swallow positionals.
func claudeAddArgs(name, url string, token bool) []string {
	a := []string{"mcp", "add", "--transport", "http", "-s", "user", name, url}
	if token {
		a = append(a, "--header", "Authorization: Bearer ${"+tokenEnvVar+"}")
	}
	return a
}

func shellWord(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'$\\") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func connectClaude(ri relayInfo, remove, dry bool) int {
	// Claude Code rewrites ~/.claude.json constantly: only its own CLI may edit it.
	var cmds [][]string
	for _, n := range ri.names {
		cmds = append(cmds, claudeRemoveArgs(n)) // makes add idempotent
		if !remove {
			cmds = append(cmds, claudeAddArgs(n, ri.url(n), ri.token))
		}
	}
	_, lookErr := exec.LookPath("claude")
	if dry || lookErr != nil {
		for _, c := range cmds {
			fmt.Print("claude")
			for _, a := range c {
				fmt.Print(" ", shellWord(a))
			}
			fmt.Println()
		}
		if lookErr != nil && !dry {
			fmt.Fprintln(os.Stderr, "ringbearer: `claude` not found on PATH; run the commands above yourself.")
			return 1
		}
		return 0
	}
	failed := 0
	for _, c := range cmds {
		out, err := exec.Command("claude", c...).CombinedOutput()
		if err == nil {
			continue
		}
		// A failed remove is fine before an add, and when the entry is already gone.
		if c[1] == "remove" && (!remove || strings.Contains(strings.ToLower(string(out)), "no mcp server found")) {
			continue
		}
		failed++
		fmt.Fprintf(os.Stderr, "claude %s: %v\n%s", strings.Join(c, " "), err, out)
	}
	verb := "registered"
	if remove {
		verb = "unregistered"
	}
	fmt.Printf("%s %d server(s) in Claude Code (user scope), %d failure(s).\n", verb, len(ri.names), failed)
	if ri.token && !remove {
		fmt.Printf("The relay requires a token: set %s in the environment Claude Code starts from.\n", tokenEnvVar)
	}
	if failed > 0 {
		return 1
	}
	return 0
}

func codexConfigPath() (string, error) {
	if h := os.Getenv("CODEX_HOME"); h != "" {
		return filepath.Join(h, "config.toml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex", "config.toml"), nil
}

func connectCodex(ri relayInfo, remove, dry bool) int {
	path, err := codexConfigPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer:", err)
		return 1
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(os.Stderr, "ringbearer:", err)
		return 1
	}
	var entries []codexEntry
	for _, n := range ri.names {
		e := codexEntry{name: n, url: ri.url(n)}
		if ri.token {
			e.tokenEnv = tokenEnvVar
		}
		entries = append(entries, e)
	}
	updated, wasStdio := rewriteCodexConfig(old, entries, remove)
	for _, n := range wasStdio {
		fmt.Printf("%s: replaced a stdio command entry by the shared URL.\n", n)
	}
	if bytes.Equal(old, updated) {
		fmt.Println("Codex config already up to date:", path)
		return 0
	}
	if dry {
		fmt.Printf("would write %s:\n%s", path, updated)
		return 0
	}
	if len(old) > 0 {
		if err := os.WriteFile(path+".bak-"+time.Now().Format("20060102-150405"), old, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "ringbearer: backup failed:", err)
			return 1
		}
	}
	if err := writeFileAtomic(path, updated); err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer:", err)
		return 1
	}
	fmt.Printf("Codex config updated (%d server(s)): %s\n", len(entries), path)
	if ri.token && !remove {
		fmt.Printf("The relay requires a token: set %s in the environment Codex starts from.\n", tokenEnvVar)
	}
	return 0
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

type codexEntry struct{ name, url, tokenEnv string }

// Keys of [mcp_servers.<name>] that connect owns; any other key (comments, startup_timeout_sec...) is kept.
var codexOwnedKeys = map[string]bool{"url": true, "bearer_token_env_var": true, "command": true, "args": true}

var bareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func tomlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func tomlKey(s string) string {
	if bareKey.MatchString(s) {
		return s
	}
	return tomlQuote(s)
}

// rewriteCodexConfig adds or replaces (remove=false) or deletes (remove=true) the mcp_servers tables of entries
// and returns the names whose stdio command was replaced. Everything else is kept byte-for-byte.
// shortcut: line-based, no real TOML parser: a multi-line string or array with a line that looks like a
// table header ("[x]") would be misread; upgrade to a TOML library if configs like that show up.
func rewriteCodexConfig(old []byte, entries []codexEntry, remove bool) ([]byte, []string) {
	nl := "\n"
	if bytes.Contains(old, []byte("\r\n")) {
		nl = "\r\n"
	}
	var lines []string
	if len(old) > 0 {
		lines = strings.SplitAfter(string(old), "\n")
		if lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
	}
	var stdio []string
	for _, e := range entries {
		var was bool
		lines, was = rewriteEntry(lines, e, remove, nl)
		if was {
			stdio = append(stdio, e.name)
		}
	}
	return []byte(strings.Join(lines, "")), stdio
}

func rewriteEntry(lines []string, e codexEntry, remove bool, nl string) (out []string, wasStdio bool) {
	found, inMain, skipping := false, false, false
	for i := 0; i < len(lines); {
		l := lines[i]
		i++
		if parts, ok := parseTomlHeader(l); ok {
			inMain, skipping = false, false
			if len(parts) >= 2 && parts[0] == "mcp_servers" && parts[1] == e.name {
				if remove { // the entry and its sub-tables (tools...) go away
					skipping = true
					continue
				}
				if len(parts) == 2 && !found {
					found, inMain = true, true
					if !strings.HasSuffix(l, "\n") {
						l += nl
					}
					out = append(out, l)
					out = append(out, codexKeyLines(e, nl)...)
					continue
				}
			}
			out = append(out, l)
			continue
		}
		if skipping {
			continue
		}
		if inMain {
			if key := tomlLineKey(l); codexOwnedKeys[key] {
				wasStdio = wasStdio || key == "command"
				for depth := bracketDepth(l); depth > 0 && i < len(lines); i++ { // multi-line args array
					depth += bracketDepth(lines[i])
				}
				continue
			}
		}
		out = append(out, l)
	}
	if !found && !remove {
		if n := len(out); n > 0 {
			if !strings.HasSuffix(out[n-1], "\n") {
				out[n-1] += nl
			}
			out = append(out, nl)
		}
		out = append(out, "[mcp_servers."+tomlKey(e.name)+"]"+nl)
		out = append(out, codexKeyLines(e, nl)...)
	}
	return out, wasStdio
}

func codexKeyLines(e codexEntry, nl string) []string {
	l := []string{"url = " + tomlQuote(e.url) + nl}
	if e.tokenEnv != "" {
		l = append(l, "bearer_token_env_var = "+tomlQuote(e.tokenEnv)+nl)
	}
	return l
}

// parseTomlHeader recognizes "[a.b.\"c d\"]" (not "[[array]]") and returns the unquoted key parts.
func parseTomlHeader(line string) ([]string, bool) {
	s := strings.TrimSpace(line)
	if !strings.HasPrefix(s, "[") || strings.HasPrefix(s, "[[") {
		return nil, false
	}
	var parts []string
	var cur strings.Builder
	var quote byte
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '.':
			parts = append(parts, strings.TrimSpace(cur.String()))
			cur.Reset()
		case c == ']':
			rest := strings.TrimSpace(s[i+1:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return nil, false
			}
			return append(parts, strings.TrimSpace(cur.String())), true
		case c == '=':
			return nil, false
		default:
			cur.WriteByte(c)
		}
	}
	return nil, false
}

// tomlLineKey returns the bare key of a "key = value" line, "" for anything else.
func tomlLineKey(line string) string {
	k, _, ok := strings.Cut(line, "=")
	k = strings.TrimSpace(k)
	if !ok || strings.HasPrefix(k, "#") {
		return ""
	}
	return k
}

// bracketDepth is the net '[' minus ']' of a line, ignoring strings and comments.
func bracketDepth(line string) int {
	d := 0
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '#':
			return d
		case c == '[':
			d++
		case c == ']':
			d--
		}
	}
	return d
}
