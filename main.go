// ringbearer hosts ONE copy of each stdio MCP server and exposes it over Streamable HTTP
// at /servers/<name>/mcp. Each server lives in its own process, restarts by itself
// if it crashes, and keeps its log in <logs>/<name>.log. Status UI at /.
package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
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
}

func main() {
	cmd, args := "run", os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "run", "install", "uninstall", "status":
			cmd, args = args[0], args[1:]
		}
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8802", "listen address")
	cfgFlag := fs.String("config", "", "configuration, same mcpServers format as mcp-proxy (default: relay.json in the current directory if it exists, else <user config dir>/ringbearer/relay.json)")
	logFlag := fs.String("logs", "", "log directory (default: logs in the current directory in the legacy layout, else <user config dir>/ringbearer/logs)")
	supervise := fs.Bool("supervise", false, "supervise the relay and restart it within ~1 s if it exits")
	fs.BoolVar(supervise, "watch", false, "alias of -supervise")
	fs.Parse(args)
	cfgPath, logDir, err := resolvePaths(*cfgFlag, *logFlag)
	if err != nil {
		log.Fatal(err)
	}

	switch cmd {
	case "install":
		fatalIf(installCmd(*addr, cfgPath, logDir))
		return
	case "uninstall":
		fatalIf(uninstallCmd())
		return
	case "status":
		statusCmd(*addr, cfgPath, logDir)
		return
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		log.Fatal(err)
	}
	if *supervise {
		log.SetOutput(io.MultiWriter(newRotatingFile(filepath.Join(logDir, "watch.log")), os.Stderr))
		watchRelay()
		return
	}
	// File first: MultiWriter stops at the first error, and an exe without a console has no valid stderr.
	log.SetOutput(io.MultiWriter(newRotatingFile(filepath.Join(logDir, "relay.log")), os.Stderr))

	if err := ensureConfig(cfgPath); err != nil {
		log.Fatal(err)
	}
	// Listen before starting the children: a port already in use must not leave orphan processes.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	reg := &registry{cfgPath: cfgPath, logDir: logDir, servers: map[string]*server{}, started: time.Now()}
	if err := reg.reload(); err != nil {
		log.Fatal(err)
	}
	go reg.watch()
	log.Printf("ringbearer listening on %s (%d servers)", *addr, len(reg.list()))
	srv := &http.Server{Handler: newMux(reg), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.Serve(ln))
}

// watchRelay restarts the relay within ~1 s if it exits: a scheduled task only restarts once per
// minute, beyond Claude Code's reconnection window (~30 s), and sessions would lose their MCPs.
// To update the exe: rename it (Windows allows this even while running), copy the new one,
// then kill the relay (not this supervisor): it restarts on the new file.
func watchRelay() {
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	var args []string
	for _, a := range os.Args[1:] {
		if a != "-watch" && a != "--watch" && a != "-supervise" && a != "--supervise" {
			args = append(args, a)
		}
	}
	for {
		started := time.Now()
		cmd := exec.Command(exe, args...)
		hideWindow(cmd)
		if err := cmd.Start(); err != nil {
			log.Printf("cannot start relay: %v", err)
		} else {
			j := attachJob(cmd.Process) // the relay (and its servers) die with this supervisor
			log.Printf("relay started, pid %d", cmd.Process.Pid)
			err := cmd.Wait()
			j.kill()
			log.Printf("relay stopped: %s", exitText(err))
		}
		if time.Since(started) < 10*time.Second {
			time.Sleep(5 * time.Second) // crash at startup (port in use, unreadable config): don't spin
		} else {
			time.Sleep(time.Second)
		}
	}
}

// registry holds the server list and reloads it when the config file changes.
type registry struct {
	cfgPath, logDir string
	started         time.Time

	mu      sync.RWMutex
	servers map[string]*server
	modTime time.Time
}

func (g *registry) get(name string) *server {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.servers[name]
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

func readConfig(path string) (map[string]serverDef, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		McpServers map[string]serverDef `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.McpServers == nil {
		return nil, fmt.Errorf("%s: mcpServers section missing", path)
	}
	defs := map[string]serverDef{}
	for name, def := range cfg.McpServers {
		if def.Enabled == nil || *def.Enabled {
			defs[name] = def
		}
	}
	return defs, nil
}

// reload applies the config: only added, removed or modified servers are touched.
// An unreadable config (e.g. file being saved) changes nothing.
func (g *registry) reload() error {
	st, statErr := os.Stat(g.cfgPath)
	defs, err := readConfig(g.cfgPath)
	g.mu.Lock()
	defer g.mu.Unlock()
	if statErr == nil {
		g.modTime = st.ModTime()
	}
	if err != nil {
		log.Printf("config ignored, nothing changed: %v", err)
		return err
	}
	for name, s := range g.servers {
		if _, ok := defs[name]; !ok {
			s.event("removed from config")
			s.stop()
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
		st, err := os.Stat(g.cfgPath)
		g.mu.RLock()
		changed := err == nil && !st.ModTime().Equal(g.modTime)
		g.mu.RUnlock()
		if changed {
			log.Printf("config changed on disk, reloading")
			g.reload()
		}
	}
}

func newMux(reg *registry) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/servers/{name}/mcp", func(w http.ResponseWriter, r *http.Request) {
		s := reg.get(r.PathValue("name"))
		if s == nil {
			http.NotFound(w, r)
			return
		}
		s.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(uiPage)
	})
	mux.HandleFunc("GET /admin/status", func(w http.ResponseWriter, r *http.Request) {
		servers := reg.list()
		out := struct {
			Uptime   string         `json:"uptime"`
			MemoryMB float64        `json:"memoryMB"`
			Servers  []serverStatus `json:"servers"`
		}{Uptime: time.Since(reg.started).Round(time.Second).String(), MemoryMB: round1(float64(relayMemory()) / (1 << 20))}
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
	return localOnly(mux)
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

// localOnly rejects requests coming from a web page on another site (DNS rebinding, required by the MCP spec).
func localOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" {
			u, err := url.Parse(o)
			if err != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") {
				http.Error(w, "origin refused", http.StatusForbidden)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
