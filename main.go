// ringbearer hosts ONE copy of each stdio MCP server and exposes it over Streamable HTTP
// at /servers/<name>/mcp. Each server lives in its own process, restarts by itself
// if it crashes, and keeps its log in <logs>/<name>.log. Status UI at /.
package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed ui.html
var uiPage []byte

type serverDef struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	Enabled *bool             `json:"enabled"`
	// Go duration ("15m"): the child is started on the first request and stopped after that long
	// without requests. Empty or "0": always running.
	IdleTimeout string `json:"idleTimeout"`
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "bridge": // no attachConsole: Claude Desktop passes pipes, and stdout carries JSON-RPC only
			os.Exit(bridgeCmd(os.Args[2:]))
		case "connect", "import", "version", "-version", "--version":
			attachConsole()
			if os.Args[1] == "connect" {
				os.Exit(connectCmd(os.Args[2:]))
			}
			if os.Args[1] == "import" {
				os.Exit(importCmd(os.Args[2:]))
			}
			fmt.Println("ringbearer", version)
			return
		case "update":
			attachConsole()
			os.Exit(updateCmd(os.Args[2:]))
		}
	}
	cmd, o, err := parseArgs(os.Args[1:])
	if cmd != "run" || err != nil {
		attachConsole() // the release exe has no console (-H windowsgui): reach the parent's to print
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfgPath, logDir, isDefaultCfg, err := resolvePaths(o.config, o.logs, exeDir())
	if err != nil {
		relayFatal(err)
	}
	// Absolute before the Chdir below and before being baked into the registered command line.
	for _, p := range []*string{&o.tlsCert, &o.tlsKey, &o.tokenFile} {
		if *p != "" {
			*p, _ = filepath.Abs(*p)
		}
	}
	token, secErr := loadToken(o)
	if secErr == nil {
		secErr = checkListen(o, token != "")
	}

	switch cmd {
	case "install":
		fatalIf(secErr)
		fatalIf(installCmd(o, cfgPath, logDir, isDefaultCfg))
		return
	case "uninstall":
		fatalIf(uninstallCmd())
		return
	case "status":
		os.Exit(statusCmd(o))
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		relayFatal(err)
	}
	if o.supervise {
		log.SetOutput(io.MultiWriter(newRotatingFile(filepath.Join(logDir, "watch.log")), os.Stderr))
		if secErr != nil {
			log.Fatal(secErr) // here rather than in a relay that would fail every 5 s
		}
		watchRelay(append([]string{"run"}, flagArgs(o, cfgPath, logDir)...), logDir)
		return
	}
	// File first: MultiWriter stops at the first error, and an exe without a console has no valid stderr.
	log.SetOutput(io.MultiWriter(newRotatingFile(filepath.Join(logDir, "relay.log")), os.Stderr))
	if secErr != nil {
		relayFatal(secErr)
	}
	// Every MCP server inherits this environment (buildCmd): remove the token variable so none of them sees it.
	// Only here: the supervisor must keep it to pass it on to the relay.
	os.Unsetenv(tokenEnvName(o))

	if err := ensureConfig(cfgPath, isDefaultCfg); err != nil {
		relayFatal(err)
	}
	// Servers in relay.json may use relative paths: resolve them against the config folder,
	// whatever the working directory of the launcher (Task Scheduler, systemd, launchd).
	if err := os.Chdir(filepath.Dir(cfgPath)); err != nil {
		relayFatal(err)
	}
	// Listen before starting the children: a port already in use must not leave orphan processes.
	ln, err := net.Listen("tcp", o.addr)
	if err != nil {
		relayFatal(err)
	}
	// checkListen resolved the name; this is the address we actually got.
	if token == "" && !ln.Addr().(*net.TCPAddr).IP.IsLoopback() {
		relayFatal(noTokenErr(o.addr))
	}
	reg := &registry{cfgPath: cfgPath, logDir: logDir, servers: map[string]*server{}, started: time.Now(), readOnlyConfig: o.readOnlyConfig}
	if o.syncClaude {
		reg.claude = &claudeSync{base: baseURL(o), cfgPath: cfgPath}
	}
	if err := reg.reload(); err != nil {
		relayFatal(err)
	}
	go reg.watch()
	log.Printf("ringbearer listening on %s (%d servers)", o.addr, len(reg.list()))
	srv := &http.Server{Handler: newMux(reg, newGuard(o.addr, o.allowHosts, token)), ReadHeaderTimeout: 10 * time.Second}
	if o.tlsCert != "" {
		// The alternative to -tls-*: a reverse proxy that terminates TLS, with -allow-host <its public name> and -token-file.
		// shortcut: the certificate is loaded once, so a renewed one needs a restart; reload it per handshake (GetCertificate) if that hurts.
		relayFatal(srv.ServeTLS(ln, o.tlsCert, o.tlsKey))
	}
	relayFatal(srv.Serve(ln))
}

// exitRelayError is the relay's exit code when it stops on its own error (port taken, unreadable config...).
// With a Go panic or runtime fatal error (2), the only exits the supervisor restarts.
const exitRelayError = 3

func relayFatal(v any) {
	log.Print(v)
	os.Exit(exitRelayError)
}

// relayCrashed: the relay stopped by itself. Anything else (TerminateProcess from taskkill, Task Manager or
// security software, which gives code 1 on Windows; a signal on Unix; Ctrl+C) is another program stopping it.
func relayCrashed(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && (ee.ExitCode() == 2 || ee.ExitCode() == exitRelayError)
}

// watchRelay restarts the relay within ~1 s if it crashes: a scheduled task only restarts once per
// minute, beyond Claude Code's reconnection window (~30 s), and sessions would lose their MCPs.
// A relay stopped by another program is not restarted, nor one that can't start (a quarantined exe): bringing
// back what security software stopped looks like malware fighting it. The supervisor then exits with code 0,
// which systemd (Restart=on-failure) and launchd (KeepAlive SuccessfulExit=false) leave alone.
// Linux and macOS: `ringbearer update` replaces the exe, then restarts the service. Windows: it prints the commands
// that end the task, move the new exe in place and start the task again (a running exe can't replace itself).
func watchRelay(args []string, logDir string) {
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	if err := writePID(logDir); err != nil {
		log.Printf("cannot write pid file: %v", err)
	}
	stop := func(why string) {
		log.Printf("%s: not restarted. To start it again: sign out and in, or `ringbearer install` with the same flags", why)
		os.Remove(pidFile(logDir))
	}
	var restart relayRestart
	for {
		started := time.Now()
		cmd := exec.Command(exe, args...)
		superviseAttr(cmd)
		if err := cmd.Start(); err != nil {
			stop(fmt.Sprintf("cannot start relay (%v)", err))
			return
		}
		j := attachJob(cmd.Process) // Windows: the Job kills the relay and its servers with the supervisor. Unix: the relay stays in the supervisor's
		// process group (Ctrl+C / launchd reach it); Linux Pdeathsig kills it; on macOS a kill -9 of the supervisor alone orphans it. Servers: Pdeathsig (Linux) or stdin EOF (macOS).
		log.Printf("relay started, pid %d", cmd.Process.Pid)
		err := cmd.Wait()
		j.kill()
		log.Printf("relay stopped: %s", exitText(err))
		if !relayCrashed(err) {
			stop("relay stopped by another program")
			return
		}
		d := restart.delay(time.Since(started))
		if restart.exits >= 3 {
			log.Printf("relay exited %d times in a row, next attempt in %s", restart.exits, d)
		}
		time.Sleep(d)
	}
}

// relayRestart is the supervisor's wait before restarting a crashed relay: about 1 s for an isolated crash, then
// doubling up to 1 min while it keeps crashing (a config error at startup). Five minutes up makes the next one isolated.
type relayRestart struct{ exits int }

func (r *relayRestart) delay(up time.Duration) time.Duration {
	if up >= 5*time.Minute {
		r.exits = 0
	}
	r.exits++
	d := time.Second
	if r.exits >= 3 {
		d = min(time.Second<<min(r.exits-1, 6), time.Minute)
	}
	if up < 10*time.Second {
		d = max(d, 5*time.Second) // crash at startup (port in use, unreadable config): don't spin
	}
	return d
}

// registry holds the server list and reloads it when the config file changes.
type registry struct {
	cfgPath, logDir string
	started         time.Time
	readOnlyConfig  bool        // -read-only-config: the dashboard can't add, edit or remove servers
	claude          *claudeSync // -sync-claude; nil when off
	cfgMu           sync.Mutex  // serializes the dashboard's writes to the config file
	applyMu         sync.Mutex  // serializes apply: a slow reload must not apply an older read of the config last

	mu       sync.RWMutex
	servers  map[string]*server
	disabled map[string]bool // in the config with "enabled": false: served by serveDisabled
	modTime  time.Time
}

func (g *registry) get(name string) *server {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.servers[name]
}

// lookup is get plus whether the name is disabled, under one lock: a reload in between must not turn it into a 404.
func (g *registry) lookup(name string) (*server, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.servers[name], g.disabled[name]
}

func (g *registry) list() []*server {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]*server, 0, len(g.servers))
	for _, s := range g.servers {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// readConfig returns the valid enabled servers, the names of the invalid ones (logged), and those of the disabled ones.
func readConfig(path string) (defs map[string]serverDef, invalid, disabled map[string]bool, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil, err
	}
	var cfg struct {
		McpServers map[string]serverDef `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.McpServers == nil {
		return nil, nil, nil, fmt.Errorf("%s: mcpServers section missing", path)
	}
	defs, invalid, disabled = map[string]serverDef{}, map[string]bool{}, map[string]bool{}
	for name, def := range cfg.McpServers {
		if def.Enabled != nil && !*def.Enabled {
			disabled[name] = true
			continue
		}
		// One bad server must not block the others: it is left out with a clear line.
		if err := checkDef(name, def); err != nil {
			log.Printf("server %q ignored: %v", name, err)
			invalid[name] = true
			continue
		}
		defs[name] = def
	}
	return defs, invalid, disabled, nil
}

// checkDef holds the rules shared by the config file and the dashboard's config API.
func checkDef(name string, def serverDef) error {
	// EqualFold: on Windows and macOS, Relay.log is relay.log.
	if strings.EqualFold(name, "relay") {
		return fmt.Errorf("the name is reserved (/admin/logs/relay is the relay's own log)")
	}
	// Under 1 s is no real use and would make the idle checker spin (or panic on a zero ticker).
	if t, err := time.ParseDuration(def.IdleTimeout); def.IdleTimeout != "" && (err != nil || t < 0 || t > 0 && t < time.Second) {
		return fmt.Errorf("idleTimeout %q is not a duration of at least 1s like \"15m\" (\"0\" or absent: never stop)", def.IdleTimeout)
	}
	return nil
}

// reload applies the config, then mirrors its disabled servers into Claude Code (-sync-claude),
// outside the registry lock: every MCP request takes it, and the sync writes a file.
func (g *registry) reload() error {
	err := g.apply()
	if err == nil && g.claude != nil {
		g.claude.set()
	}
	return err
}

// apply: only added, removed or modified servers are touched.
// An unreadable config (e.g. file being saved) changes nothing.
func (g *registry) apply() error {
	// Before the read. Lock order: cfgMu (config API), then applyMu, then mu.
	g.applyMu.Lock()
	defer g.applyMu.Unlock()
	st, statErr := os.Stat(g.cfgPath)
	defs, invalid, disabled, err := readConfig(g.cfgPath)
	g.mu.Lock()
	defer g.mu.Unlock()
	if statErr == nil {
		g.modTime = st.ModTime()
	}
	if err != nil {
		log.Printf("config ignored, nothing changed: %v", err)
		return err
	}
	g.disabled = disabled
	for name, s := range g.servers {
		if invalid[name] { // fail-safe: a typo must not stop a running server
			s.event("invalid definition in config, previous one kept")
			continue
		}
		if _, ok := defs[name]; !ok {
			if disabled[name] {
				// Its sessions now reach the stub: they re-list and get empty lists, instead of calling tools that are gone.
				s.mu.Lock()
				init := s.initResult
				s.mu.Unlock()
				s.broadcastListChanged(init)
			}
			s.event("removed from config")
			s.remove()
			delete(g.servers, name)
		}
	}
	for name, def := range defs {
		if s, ok := g.servers[name]; ok {
			if s.setDef(def) && !s.isStopped() {
				s.event("config changed")
				s.restart()
			}
			continue
		}
		path := filepath.Join(g.logDir, name+".log")
		s := newServer(name, def, newRotatingFile(path))
		s.logPath = path
		g.servers[name] = s
		go s.supervise()
	}
	return nil
}

func (g *registry) watch() {
	for range time.Tick(2 * time.Second) {
		for _, s := range g.list() {
			s.expireSessions()
		}
		st, err := os.Stat(g.cfgPath)
		g.mu.RLock()
		changed := err == nil && !st.ModTime().Equal(g.modTime)
		g.mu.RUnlock()
		if changed {
			log.Printf("config changed on disk, reloading")
			g.reload()
		} else if g.claude != nil {
			g.claude.run() // retries a failed sync
		}
	}
}

func newMux(reg *registry, g *guard) http.Handler {
	mux := http.NewServeMux()
	mcp := func(serve func(*server, http.ResponseWriter, *http.Request), stub bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s, disabled := reg.lookup(r.PathValue("name"))
			if s == nil && !(stub && disabled) {
				http.NotFound(w, r)
				return
			}
			// A JSON content type forces a CORS preflight on any cross-origin page; SDK clients always send it.
			if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); r.Method == http.MethodPost && (err != nil || mt != "application/json") {
				http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
				return
			}
			if s == nil {
				serveDisabled(w, r, r.PathValue("name"))
				return
			}
			serve(s, w, r)
		}
	}
	mux.HandleFunc("/servers/{name}/mcp", mcp((*server).ServeHTTP, true))
	// shortcut: a disabled server's legacy HTTP+SSE endpoint stays a 404 (the stub would need an endpoint stream and
	// a session table); add it if a client still on HTTP+SSE shows disabled servers as failed.
	mux.HandleFunc("/servers/{name}/sse", mcp((*server).sse, false))
	mux.HandleFunc("GET /admin/calls", func(w http.ResponseWriter, r *http.Request) {
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		calls, seq := activity.since(since)
		writeJSON(w, map[string]any{"seq": seq, "calls": calls})
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("Referrer-Policy", "no-referrer")
		w.Write(uiPage)
	})
	mux.HandleFunc("GET /admin/status", func(w http.ResponseWriter, r *http.Request) {
		servers := reg.list()
		_, port, _ := net.SplitHostPort(fmt.Sprint(r.Context().Value(http.LocalAddrContextKey)))
		out := struct {
			Uptime   string         `json:"uptime"`
			MemoryMB float64        `json:"memoryMB"`
			Servers  []serverStatus `json:"servers"`
			Port     string         `json:"port"` // the relay's own port: the dashboard tells a reverse proxy from the relay serving HTTPS itself
		}{Uptime: time.Since(reg.started).Round(time.Second).String(), MemoryMB: round1(float64(relayMemory()) / (1 << 20)), Port: port}
		for _, s := range servers {
			out.Servers = append(out.Servers, s.status())
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("POST /admin/reload", func(w http.ResponseWriter, r *http.Request) {
		if err := reg.reload(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /admin/logs/{name}", func(w http.ResponseWriter, r *http.Request) {
		path := filepath.Join(reg.logDir, "relay.log")
		if name := r.PathValue("name"); name != "relay" {
			s := reg.get(name)
			if s == nil || s.logPath == "" {
				http.NotFound(w, r)
				return
			}
			path = s.logPath
		}
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		if n <= 0 {
			n = 200
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, tailLines(path, n))
	})
	mux.HandleFunc("POST /admin/servers/{name}/{action}", func(w http.ResponseWriter, r *http.Request) {
		s := reg.get(r.PathValue("name"))
		if s == nil {
			http.NotFound(w, r)
			return
		}
		switch r.PathValue("action") {
		case "stop":
			s.stop()
		case "start":
			s.start()
		case "restart":
			s.restart()
		default:
			http.NotFound(w, r)
			return
		}
		writeJSON(w, s.status())
	})
	handleConfig(mux, reg)
	return g.wrap(mux)
}

// tailLines returns the last n lines of a file (reads at most the last 256 KB).
func tailLines(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	const max = 256 << 10
	if st, err := f.Stat(); err == nil && st.Size() > max {
		f.Seek(-max, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	lines := strings.Split(strings.TrimRight(string(b), "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
