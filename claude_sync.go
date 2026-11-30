package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
)

// claudeSettingsFile is Claude Code's user settings file; a var so tests point it to a temp file.
var claudeSettingsFile = func() (string, error) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, "settings.json"), nil
}

// claudeSync (-sync-claude) mirrors the dashboard's Enable/Disable into Claude Code: a server disabled in relay.json
// gets a deniedMcpServers entry with its relay URL in Claude Code's user settings, which hides it in every project
// (/mcp's Disable only covers one), so a disabled server no longer shows as failed. Re-enabling removes the entry.
type claudeSync struct {
	base    string // scheme://host:port of this relay, as `connect claude` registers it
	cfgPath string // relay.json

	mu      sync.Mutex
	pending bool   // relay.json changed since the last successful sync
	lastErr string // logged once, not on every retry
}

// set marks a reload and syncs. Called without the registry lock: it writes a file.
func (c *claudeSync) set() {
	c.mu.Lock()
	c.pending = true
	c.mu.Unlock()
	c.run()
}

// run syncs if a reload is not applied yet. relay.json is read here, under c.mu, so that two concurrent reloads
// can't apply an older state last. The registry's watch tick calls it too, to retry a failed sync: Claude Code
// rewrites settings.json while it runs (/model, /config), and on Windows a file held open fails the rename.
func (c *claudeSync) run() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.pending {
		return
	}
	want, err := disabledServers(c.cfgPath)
	path := ""
	if err == nil {
		path, err = claudeSettingsFile()
	}
	var denied []string
	if err == nil {
		denied, err = syncDenied(path, c.base, want)
	}
	if err != nil {
		if !errors.Is(err, errChanged) && err.Error() != c.lastErr {
			log.Printf("claude sync (retried every 2 s): %v", err)
		}
		c.lastErr = err.Error()
		return
	}
	c.pending, c.lastErr = false, ""
	if denied != nil {
		list := strings.Join(denied, ", ")
		if list == "" {
			list = "none"
		}
		log.Printf("claude sync: %s updated, disabled servers denied: %s", path, list)
	}
}

// syncDenied makes deniedMcpServers in the Claude Code settings file match want. Only entries
// {"serverUrl": <this relay's URL for a server of relay.json>} are added or removed: the user's other
// entries, other keys and key order stay. Nothing is written when nothing changes, when the file is not
// valid JSON, or when Claude Code's folder does not exist. denied is nil when nothing was written.
func syncDenied(path, base string, want map[string]bool) (denied []string, err error) {
	// A settings.json symlinked from a dotfiles repo: the .bak check below must look next to the target, where replaceFile writes it.
	if p, e := filepath.EvalSymlinks(path); e == nil {
		path = p
	}
	old, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, e := os.Stat(filepath.Dir(path)); e != nil {
			return nil, nil // Claude Code is not installed for this user
		}
		old, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	top, err := objectFields(old)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	i := slices.IndexFunc(top, func(f field) bool { return f.key == "deniedMcpServers" })
	var entries []json.RawMessage
	if i >= 0 {
		if err := json.Unmarshal(top[i].val, &entries); err != nil {
			return nil, fmt.Errorf("%s: deniedMcpServers: %w", path, err)
		}
	}
	ri := relayInfo{base: base}
	owner := map[string]string{} // relay URL -> server name, for the servers of relay.json only
	for n, off := range want {
		owner[ri.url(n)] = n
		if off {
			denied = append(denied, n)
		}
	}
	sort.Strings(denied)
	out, have := []json.RawMessage{}, map[string]bool{}
	for _, e := range entries {
		var d struct {
			ServerURL string `json:"serverUrl"`
		}
		json.Unmarshal(e, &d) // not an object with a string serverUrl: not ours, kept as is
		if n, ours := owner[d.ServerURL]; ours {
			if !want[n] || have[n] {
				continue // enabled again, or a duplicate
			}
			have[n] = true
		}
		out = append(out, e)
	}
	for _, n := range denied {
		if !have[n] {
			e, _ := marshal(map[string]string{"serverUrl": ri.url(n)}, "")
			out = append(out, bytes.TrimSpace(e))
		}
	}
	val, _ := marshal(out, "")
	switch {
	case i < 0 && len(out) == 0, i >= 0 && sameJSON(top[i].val, val):
		return nil, nil
	case i < 0:
		top = append(top, field{"deniedMcpServers", val})
	case len(out) == 0:
		top = slices.Delete(top, i, i+1) // it only held this relay's entries
	default:
		top[i].val = val
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, encodeFields(top), "", "  "); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	// The first backup holds the file as the user left it: later syncs must not replace it.
	if err := replaceFile(path, old, old != nil && !fileExists(path+".bak"), buf.Bytes(), nil); err != nil {
		return nil, err
	}
	if denied == nil {
		denied = []string{} // written: the caller logs it even when no server is denied any more
	}
	return denied, nil
}

// disabledServers lists every server of relay.json, true when "enabled": false.
func disabledServers(cfgPath string) (map[string]bool, error) {
	_, _, servers, err := readConfigDoc(cfgPath)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for n, raw := range servers {
		var d struct {
			Enabled *bool `json:"enabled"`
		}
		json.Unmarshal(raw, &d) // a malformed entry counts as enabled: never deny on a guess
		out[n] = d.Enabled != nil && !*d.Enabled
	}
	return out, nil
}
