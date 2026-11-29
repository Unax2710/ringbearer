// mcp-relay héberge UNE copie de chaque serveur MCP stdio et l'expose en Streamable HTTP
// sur /servers/<nom>/mcp. Chaque serveur vit dans son propre processus, redémarre seul
// s'il plante, et garde son journal dans <logs>/<nom>.log. Interface d'état sur /.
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
	addr := flag.String("addr", "127.0.0.1:8802", "adresse d'écoute")
	cfgPath := flag.String("config", "relay.json", "configuration (même format mcpServers que mcp-proxy)")
	logDir := flag.String("logs", "logs", "dossier des journaux")
	watch := flag.Bool("watch", false, "surveille le relais et le relance en ~1 s s'il s'arrête")
	flag.Parse()

	if err := os.MkdirAll(*logDir, 0o755); err != nil {
		log.Fatal(err)
	}
	if *watch {
		log.SetOutput(io.MultiWriter(newRotatingFile(filepath.Join(*logDir, "watch.log")), os.Stderr))
		watchRelay()
		return
	}
	// Fichier en premier : MultiWriter s'arrête à la première erreur, et un exe sans console n'a pas de stderr valide.
	log.SetOutput(io.MultiWriter(newRotatingFile(filepath.Join(*logDir, "relay.log")), os.Stderr))

	// Écouter avant de lancer les enfants : un port déjà pris ne doit pas laisser de processus orphelins.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	reg := &registry{cfgPath: *cfgPath, logDir: *logDir, servers: map[string]*server{}, started: time.Now()}
	if err := reg.reload(); err != nil {
		log.Fatal(err)
	}
	go reg.watch()
	log.Printf("mcp-relay écoute sur %s (%d serveurs)", *addr, len(reg.list()))
	srv := &http.Server{Handler: newMux(reg), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.Serve(ln))
}

// watchRelay relance le relais en ~1 s s'il s'arrête : une tâche planifiée ne relance qu'une fois par
// minute, au-delà de la fenêtre de reconnexion de Claude Code (~30 s), et les sessions perdraient leurs MCP.
// Pour mettre à jour l'exe : le renommer (Windows l'autorise même en cours d'exécution), copier le nouveau,
// puis tuer le relais (pas ce superviseur) : il repart sur le nouveau fichier.
func watchRelay() {
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	var args []string
	for _, a := range os.Args[1:] {
		if a != "-watch" && a != "--watch" {
			args = append(args, a)
		}
	}
	for {
		started := time.Now()
		cmd := exec.Command(exe, args...)
		hideWindow(cmd)
		if err := cmd.Start(); err != nil {
			log.Printf("relais impossible à lancer : %v", err)
		} else {
			j := attachJob(cmd.Process) // le relais (et ses serveurs) meurent avec ce superviseur
			log.Printf("relais lancé, pid %d", cmd.Process.Pid)
			err := cmd.Wait()
			j.kill()
			log.Printf("relais arrêté : %s", exitText(err))
		}
		if time.Since(started) < 10*time.Second {
			time.Sleep(5 * time.Second) // plantage au démarrage (port pris, config illisible) : ne pas boucler à vide
		} else {
			time.Sleep(time.Second)
		}
	}
}

// registry tient la liste des serveurs et la recharge quand le fichier de config change.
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
		return nil, fmt.Errorf("%s : %w", path, err)
	}
	if cfg.McpServers == nil {
		return nil, fmt.Errorf("%s : section mcpServers absente", path)
	}
	defs := map[string]serverDef{}
	for name, def := range cfg.McpServers {
		if def.Enabled == nil || *def.Enabled {
			defs[name] = def
		}
	}
	return defs, nil
}

// reload applique la config : seuls les serveurs ajoutés, retirés ou modifiés sont touchés.
// Une config illisible (ex. fichier en cours d'enregistrement) ne change rien.
func (g *registry) reload() error {
	st, statErr := os.Stat(g.cfgPath)
	defs, err := readConfig(g.cfgPath)
	g.mu.Lock()
	defer g.mu.Unlock()
	if statErr == nil {
		g.modTime = st.ModTime()
	}
	if err != nil {
		log.Printf("config ignorée, rien n'est changé : %v", err)
		return err
	}
	for name, s := range g.servers {
		if _, ok := defs[name]; !ok {
			s.event("retiré de la config")
			s.stop()
			delete(g.servers, name)
		}
	}
	for name, def := range defs {
		if s, ok := g.servers[name]; ok {
			if s.setDef(def) && !s.isStopped() {
				s.event("config modifiée")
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
			log.Printf("config modifiée sur disque, rechargement")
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

// tailLines renvoie les n dernières lignes d'un fichier (lecture des 256 derniers Ko au plus).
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

// localOnly refuse les requêtes venues d'une page web d'un autre site (DNS rebinding, exigé par la spec MCP).
func localOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" {
			u, err := url.Parse(o)
			if err != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") {
				http.Error(w, "origine refusée", http.StatusForbidden)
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
