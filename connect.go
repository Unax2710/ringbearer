package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// version is set at release time: -ldflags "-X main.version=1.2.3".
var version = "dev"

// relayInfo is what connect needs to know about the relay.
type relayInfo struct {
	names    []string // enabled servers, sorted
	base     string   // scheme://host:port
	tokenEnv string   // env var clients read the bearer token from; "" when the relay has no token
	cfgPath  string
	readOnly bool     // -read-only-config: import must not write the relay config
	bridge   []string // flags for `ringbearer bridge`, only those that differ from the defaults
	exe      string   // the registered relay binary; "" when none is registered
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

func loadRelayInfo() (relayInfo, error) {
	var rargs []string
	var exe string
	if args, _, ok := autostartStatus(); ok && len(args) > 0 {
		exe, rargs = args[0], args[1:]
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
	defs, _, _, err := readConfig(cfg)
	if err != nil {
		return relayInfo{}, err
	}
	var ri relayInfo
	for n := range defs {
		ri.names = append(ri.names, n)
	}
	sort.Strings(ri.names)
	cert, _ := flagValue(rargs, "tls-cert")
	ri.base = baseURL(options{addr: addr, tlsCert: cert})
	if v, ok := flagValue(rargs, "token-env"); ok {
		ri.tokenEnv = v
	} else if _, ok := flagValue(rargs, "token-file"); ok {
		ri.tokenEnv = defaultTokenEnv
	} else if c, v := probeVersion(options{addr: addr, tlsCert: cert}); c == http.StatusUnauthorized && v != "" {
		// No token flag registered, yet the relay wants one: it reads the default variable (set with setx on Windows).
		ri.tokenEnv = defaultTokenEnv
	}
	ri.cfgPath, ri.exe = cfg, exe
	for _, a := range rargs {
		// A boolean flag: flagValue misses it when it is last.
		a = strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")
		ri.readOnly = ri.readOnly || a == "read-only-config" || a == "read-only-config=true"
	}
	for _, f := range []string{"addr", "tls-cert", "token-file", "token-env"} {
		if v, ok := flagValue(rargs, f); ok && !(f == "addr" && v == defaultAddr) {
			ri.bridge = append(ri.bridge, "-"+f, v)
		}
	}
	return ri, nil
}

func (r relayInfo) url(name string) string {
	return r.base + "/servers/" + url.PathEscape(name) + "/mcp"
}

// connectCmd returns the exit code.
func connectCmd(args []string) int {
	if len(args) == 0 || (args[0] != "claude" && args[0] != "codex" && args[0] != "desktop") {
		fmt.Fprintln(os.Stderr, "usage: ringbearer connect claude|codex|desktop [-only a,b] [-remove] [-dry-run]")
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
		for i := range names {
			names[i] = strings.TrimSpace(names[i])
		}
		for _, n := range names {
			// -remove accepts names no longer in the config: that is the point of removing them.
			if !*remove && !contains(ri.names, n) {
				fmt.Fprintf(os.Stderr, "ringbearer: unknown or disabled server %q (have: %s)\n", n, strings.Join(ri.names, ", "))
				return 1
			}
		}
		ri.names = names
	}
	if target == "desktop" {
		return connectDesktop(os.Stdout, ri, *remove, *dry)
	}
	return connectCLI(target, ri, *remove, *dry)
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
func claudeAddArgs(name, url, tokenEnv string) []string {
	a := []string{"mcp", "add", "--transport", "http", "-s", "user", name, url}
	if tokenEnv != "" {
		a = append(a, "--header", "Authorization: Bearer ${"+tokenEnv+"}")
	}
	return a
}

// notFound matches the "already gone" messages of `claude mcp remove` and `codex mcp remove`.
func notFound(out string) bool {
	out = strings.ToLower(out)
	return strings.Contains(out, "no mcp server named") || strings.Contains(out, "no mcp server found")
}

func shellWord(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'$\\") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// codexAddArgs: `codex mcp add` on an existing name replaces the whole entry (per-tool sub-tables included).
func codexAddArgs(name, url, tokenEnv string) []string {
	a := []string{"mcp", "add", name, "--url", url}
	if tokenEnv != "" {
		a = append(a, "--bearer-token-env-var", tokenEnv)
	}
	return a
}

// connectCLI registers the servers through the client's own CLI: both Claude Code and Codex rewrite
// their config files themselves, so we never edit them.
func connectCLI(bin string, ri relayInfo, remove, dry bool) int {
	_, lookErr := exec.LookPath(bin)
	var codexList map[string]codexServer
	if !remove && lookErr == nil && bin == "codex" {
		out, _ := exec.Command("codex", "mcp", "list", "--json").Output()
		codexList = parseCodexList(out) // unreadable list: nothing is skipped, everything is (re)added
	}
	var cmds [][]string
	for _, n := range ri.names {
		if !remove && lookErr == nil {
			same, exists := false, false
			if bin == "claude" {
				out, err := exec.Command("claude", "mcp", "get", n).CombinedOutput()
				same, exists = err == nil && claudeConnected(string(out), ri.url(n), ri.tokenEnv), err == nil
			} else {
				same, exists = codexList[n].matches(ri.url(n), ri.tokenEnv), codexList[n].name != ""
			}
			if same {
				fmt.Println("already connected:", n)
				continue
			}
			switch {
			case exists && bin == "codex":
				fmt.Printf("%s: replacing the existing entry; Codex drops its per-tool settings ([mcp_servers.%s.tools.*]).\n", n, n)
			case exists:
				fmt.Printf("%s: replacing the existing Claude Code entry with the same name.\n", n)
			}
		}
		switch {
		case remove && bin == "claude":
			cmds = append(cmds, claudeRemoveArgs(n))
		case remove:
			cmds = append(cmds, []string{"mcp", "remove", n})
		case bin == "claude":
			cmds = append(cmds, claudeRemoveArgs(n), claudeAddArgs(n, ri.url(n), ri.tokenEnv)) // remove makes add idempotent
		default:
			cmds = append(cmds, codexAddArgs(n, ri.url(n), ri.tokenEnv))
		}
	}
	if dry || lookErr != nil {
		for _, c := range cmds {
			fmt.Print(bin)
			for _, a := range c {
				fmt.Print(" ", shellWord(a))
			}
			fmt.Println()
		}
		if lookErr != nil && !dry {
			fmt.Fprintf(os.Stderr, "ringbearer: `%s` not found on PATH; run the commands above yourself.\n", bin)
			return 1
		}
		return 0
	}
	failed := 0
	for _, c := range cmds {
		out, err := exec.Command(bin, c...).CombinedOutput()
		if err == nil {
			continue
		}
		// A failed remove is fine before an add, and when the entry is already gone.
		if c[1] == "remove" && ((!remove && bin == "claude") || notFound(string(out))) {
			continue
		}
		failed++
		fmt.Fprintf(os.Stderr, "%s %s: %v\n%s", bin, strings.Join(c, " "), err, out)
	}
	verb := "registered"
	if remove {
		verb = "unregistered"
	}
	fmt.Printf("%s %d server(s) in %s, %d failure(s).\n", verb, len(ri.names), bin, failed)
	if ri.tokenEnv != "" && !remove {
		fmt.Printf("The relay requires a token: set %s in the environment %s starts from.\n", ri.tokenEnv, bin)
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// codexServer is the part of an entry of `codex mcp list --json` that connect compares.
type codexServer struct{ name, typ, url, bearer string }

func (c codexServer) matches(url, tokenEnv string) bool {
	return c.name != "" && c.typ == "streamable_http" && c.url == url && c.bearer == tokenEnv
}

func parseCodexList(raw []byte) map[string]codexServer {
	var list []struct {
		Name      string `json:"name"`
		Transport struct {
			Type   string `json:"type"`
			URL    string `json:"url"`
			Bearer string `json:"bearer_token_env_var"`
		} `json:"transport"`
	}
	m := map[string]codexServer{}
	if json.Unmarshal(raw, &list) != nil {
		return m
	}
	for _, e := range list {
		m[e.Name] = codexServer{e.Name, e.Transport.Type, e.Transport.URL, e.Transport.Bearer}
	}
	return m
}

// claudeConnected reads `claude mcp get <name>`: a user-scope http entry with this URL and,
// when a token is expected, the Authorization header naming the same env var (none otherwise).
func claudeConnected(out, url, tokenEnv string) bool {
	var user, http, urlOK bool
	for _, l := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), ":")
		v = strings.TrimSpace(v)
		switch k {
		case "Scope":
			user = strings.HasPrefix(v, "User")
		case "Type":
			http = v == "http"
		case "URL":
			urlOK = v == url
		}
	}
	if tokenEnv == "" {
		return user && http && urlOK && !strings.Contains(out, "Authorization")
	}
	return user && http && urlOK && strings.Contains(out, "Bearer ${"+tokenEnv+"}")
}
