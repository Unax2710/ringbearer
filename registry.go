package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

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
	applied  bool // the first apply adds every server: only later ones are "added" in the history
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
		// Trimmed once, here: the cap counts and clients get the same text as the dashboard, and blank means none.
		def.Instructions = strings.TrimSpace(def.Instructions)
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
	// EqualFold: on Windows, Relay.log is relay.log.
	if strings.EqualFold(name, "relay") {
		return fmt.Errorf("the name is reserved (/admin/logs/relay is the relay's own log)")
	}
	if strings.EqualFold(name, "watch") {
		return fmt.Errorf("the name is reserved (watch.log is the supervisor's log)")
	}
	// Only what breaks <name>.log: the dashboard's stricter serverName rule would drop working hand-written names ("my server").
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return fmt.Errorf("the name can't contain '/' or '\\', nor be \".\" or \"..\" (its log file is <name>.log)")
	}
	if strings.TrimSpace(def.Command) == "" {
		return fmt.Errorf("command is required (only stdio servers are supported: an entry with only a \"url\" has nothing to run)")
	}
	// Under 1 s is no real use and would make the idle checker spin (or panic on a zero ticker).
	if t, err := time.ParseDuration(def.IdleTimeout); def.IdleTimeout != "" && (err != nil || t < 0 || t > 0 && t < time.Second) {
		return fmt.Errorf("idleTimeout %q is not a duration of at least 1s like \"15m\" (\"0\" or absent: never stop)", def.IdleTimeout)
	}
	if t, err := time.ParseDuration(def.CallTimeout); def.CallTimeout != "" && (err != nil || t < 0 || t > 0 && t < time.Second) {
		return fmt.Errorf("callTimeout %q is not a duration of at least 1s like \"10m\" (\"0\" for no limit, absent: %s)", def.CallTimeout, defaultCallTimeout)
	}
	if def.Intent != "" && def.Intent != "on" && def.Intent != "off" {
		return fmt.Errorf("intent is %q, not \"on\" or \"off\" (absent: on)", def.Intent)
	}
	// Every session sends them to the model: a cap keeps that cost bounded.
	if n := utf8.RuneCountInString(def.Instructions); n > maxInstructions {
		return fmt.Errorf("instructions are %d characters long, over the limit of %d", n, maxInstructions)
	}
	o := def.Optimize
	if o.unknown != "" {
		return fmt.Errorf("optimize has %q, which is not a rule (compact, dropEmpty or spill)", o.unknown)
	}
	for _, r := range [...][2]string{{"compact", o.Compact}, {"dropEmpty", o.DropEmpty}, {"spill", o.Spill}} {
		switch r[1] {
		case "", "off", "observe", "on":
		default:
			return fmt.Errorf("optimize.%s is %q, not \"off\", \"observe\" or \"on\"", r[0], r[1])
		}
	}
	// The client keeps the first 2,000 bytes of a spilled text: a lower threshold would spill texts it gets whole.
	if def.SpillBytes != 0 && def.SpillBytes < minSpillBytes {
		return fmt.Errorf("spillBytes is %d, under the minimum of %d (absent: %d)", def.SpillBytes, minSpillBytes, defaultSpillBytes)
	}
	return nil
}

const maxInstructions = 2000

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
			activity.event(name, "config", "removed") // after remove: a later tools/list answer is not queued past it
			delete(g.servers, name)
		}
	}
	for name, def := range defs {
		if s, ok := g.servers[name]; ok {
			if s.setDef(def) {
				activity.event(name, "config", "changed")
				if !s.isStopped() {
					s.event("config changed")
					s.restart()
				}
			}
			continue
		}
		path := filepath.Join(g.logDir, name+".log")
		s := newServer(name, def, newRotatingFile(path))
		s.logPath = path
		g.servers[name] = s
		if g.applied {
			activity.event(name, "config", "added")
		}
		go s.supervise()
	}
	g.applied = true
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
