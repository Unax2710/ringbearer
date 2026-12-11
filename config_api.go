package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// redacted stands for an env value the API never returns; sent back in a PUT, it keeps the current value.
const redacted = "__redacted__"

var serverName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// apiServer is a server definition as the dashboard edits it. Secrets belong in env as ${VAR}, not in args:
// args are returned as they are.
type apiServer struct {
	Command      string            `json:"command"`
	Args         []string          `json:"args,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Enabled      *bool             `json:"enabled,omitempty"`
	IdleTimeout  string            `json:"idleTimeout,omitempty"`
	Instructions string            `json:"instructions,omitempty"`
	Optimize     optimizeDef       `json:"optimize,omitzero"`
	SpillBytes   int               `json:"spillBytes,omitempty"`
	CallTimeout  string            `json:"callTimeout,omitempty"`

	Intent        string   `json:"intent,omitempty"`
	IntentExclude []string `json:"intentExclude,omitempty"`
}

// validate adds to checkDef (shared with the config file) what only the dashboard enforces:
// existing hand-written entries keep working, but new ones are clean.
func (d apiServer) validate(name string) error {
	if !serverName.MatchString(name) {
		return fmt.Errorf("invalid name %q: 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit", name)
	}
	for k := range d.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return fmt.Errorf("invalid env variable name %q", k)
		}
	}
	return checkDef(name, serverDef(d))
}

func handleConfig(mux *http.ServeMux, reg *registry) {
	mux.HandleFunc("GET /admin/config", func(w http.ResponseWriter, r *http.Request) {
		reg.cfgMu.Lock() // on Windows, reading while the rename runs can make the rename fail
		_, _, servers, err := readConfigDoc(reg.cfgPath)
		reg.cfgMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := map[string]apiServer{}
		for name, raw := range servers {
			var d apiServer
			if err := json.Unmarshal(raw, &d); err != nil {
				http.Error(w, fmt.Sprintf("mcpServers.%s: %v", name, err), http.StatusInternalServerError)
				return
			}
			for k, v := range d.Env {
				if envRef.FindString(v) != v { // anything but exactly one ${VAR} may be a secret
					d.Env[k] = redacted
				}
			}
			out[name] = d
		}
		writeJSON(w, struct {
			Path     string               `json:"path"`
			ReadOnly bool                 `json:"readOnly"`
			Servers  map[string]apiServer `json:"servers"`
		}{reg.cfgPath, reg.readOnlyConfig, out})
	})

	mux.HandleFunc("PUT /admin/config/servers/{name}", func(w http.ResponseWriter, r *http.Request) {
		if reg.readOnlyConfig {
			http.Error(w, "config editing disabled", http.StatusForbidden)
			return
		}
		name := r.PathValue("name")
		var def apiServer
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		err := dec.Decode(&def)
		if _, e := dec.Token(); err == nil && e != io.EOF {
			err = fmt.Errorf("unexpected data after the JSON object")
		}
		if err != nil {
			http.Error(w, "invalid server definition: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := def.validate(name); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reg.cfgMu.Lock()
		defer reg.cfgMu.Unlock()
		old, top, servers, err := readConfigDoc(reg.cfgPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, existed := servers[name]
		if existed && r.Header.Get("If-None-Match") == "*" { // the Add form: never replace an existing server
			http.Error(w, fmt.Sprintf("%s already exists", name), http.StatusPreconditionFailed)
			return
		}
		if n := caseTwin(servers, name); !existed && n != "" {
			http.Error(w, fmt.Sprintf("%s already exists: names must differ by more than case", n), http.StatusBadRequest)
			return
		}
		cur := map[string]json.RawMessage{}
		var curEnv map[string]string
		if raw, ok := servers[name]; ok {
			err = json.Unmarshal(raw, &cur)
			if err == nil && cur["env"] != nil {
				err = json.Unmarshal(cur["env"], &curEnv)
			}
			if err != nil {
				http.Error(w, fmt.Sprintf("mcpServers.%s: %v", name, err), http.StatusInternalServerError)
				return
			}
		}
		for k, v := range def.Env {
			if v != redacted {
				continue
			}
			prev, ok := curEnv[k]
			if !ok {
				http.Error(w, fmt.Sprintf("env %s: no current value to keep, type one", k), http.StatusBadRequest)
				return
			}
			def.Env[k] = prev
		}
		// Replace the known fields (an absent one is cleared), keep the others (e.g. "type").
		for _, k := range []string{"command", "args", "env", "enabled", "idleTimeout", "instructions", "optimize", "spillBytes", "callTimeout", "intent", "intentExclude"} {
			delete(cur, k)
		}
		known, _ := marshal(def, "")
		json.Unmarshal(known, &cur)
		servers[name], _ = marshal(cur, "")
		if err := saveConfig(reg, name, old, top, servers); err != nil {
			http.Error(w, err.Error(), saveStatus(err))
			return
		}
		verb := "added"
		if existed {
			verb = "updated"
		}
		log.Printf("config: server %s %s", name, verb)
		if err := reg.reload(); err != nil {
			http.Error(w, "saved, but not applied: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if s := reg.get(name); s != nil {
			writeJSON(w, s.status())
		} else {
			w.WriteHeader(http.StatusNoContent) // disabled: no process, no status
		}
	})

	mux.HandleFunc("DELETE /admin/config/servers/{name}", func(w http.ResponseWriter, r *http.Request) {
		if reg.readOnlyConfig {
			http.Error(w, "config editing disabled", http.StatusForbidden)
			return
		}
		name := r.PathValue("name")
		reg.cfgMu.Lock()
		defer reg.cfgMu.Unlock()
		old, top, servers, err := readConfigDoc(reg.cfgPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, ok := servers[name]; !ok {
			http.NotFound(w, r)
			return
		}
		delete(servers, name)
		if err := saveConfig(reg, "", old, top, servers); err != nil {
			http.Error(w, err.Error(), saveStatus(err))
			return
		}
		log.Printf("config: server %s removed", name)
		if err := reg.reload(); err != nil {
			http.Error(w, "saved, but not applied: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// caseTwin returns the name in servers that equals name ignoring case, or "". Names must differ by more than case:
// log files would collide on Windows, and the names confuse people anyway.
func caseTwin(servers map[string]json.RawMessage, name string) string {
	for n := range servers {
		if strings.EqualFold(n, name) {
			return n
		}
	}
	return ""
}

// readConfigDoc reads relay.json as raw JSON, so the keys the dashboard doesn't know survive a write.
func readConfigDoc(path string) (raw []byte, top, servers map[string]json.RawMessage, err error) {
	if raw, err = os.ReadFile(path); err != nil {
		return
	}
	if err = json.Unmarshal(raw, &top); err == nil && top["mcpServers"] != nil {
		err = json.Unmarshal(top["mcpServers"], &servers)
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if top == nil {
		top = map[string]json.RawMessage{}
	}
	if servers == nil {
		servers = map[string]json.RawMessage{}
	}
	return
}

// saveConfig keeps the previous version as relay.json.bak, then replaces the file atomically:
// a crash mid-write leaves the old file, never a truncated one. Keys come out sorted.
// edited: the server just written, which the relay must accept.
func saveConfig(reg *registry, edited string, old []byte, top, servers map[string]json.RawMessage) error {
	top["mcpServers"], _ = marshal(servers, "")
	data, err := marshal(top, "  ")
	if err != nil {
		return err
	}
	// The relay refuses to start on a config it can't read: never put one in place.
	return replaceFile(reg.cfgPath, old, true, data, func(tmp string) error {
		if _, invalid, _, e := readConfig(tmp); e != nil {
			return &rejectedErr{e}
		} else if invalid[edited] {
			return &rejectedErr{fmt.Errorf("server %s is invalid", edited)}
		}
		return nil
	})
}

// errChanged: another process (the relay's dashboard, `ringbearer import desktop`, an editor, Claude Desktop) wrote
// the file between the caller's read and its write; writing would silently drop that change.
var errChanged = errors.New("config changed meanwhile (another program wrote it); nothing was written, retry")

// replaceFile writes data to path atomically, after keeping old as path.bak if backup:
// a crash mid-write leaves the old file, never a truncated one. check (optional) vets the temp file first.
// old is what the caller read and edited (nil: the file did not exist); if the file no longer holds it, errChanged.
func replaceFile(path string, old []byte, backup bool, data []byte, check func(tmp string) error) error {
	// A file symlinked from a dotfiles repo stays a link: the target is what gets replaced. A missing file: path itself.
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	// The temp file is 0600: the file may hold secrets, so it stays that way on Unix after an edit.
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && check != nil {
		err = check(f.Name())
	}
	// Before the .bak too: an aborted write must leave the backup alone.
	// shortcut: a write landing between this check and the rename is still lost (no lock across processes); lock the file if that ever shows up.
	if err == nil {
		cur, e := os.ReadFile(path)
		switch {
		case e != nil && !errors.Is(e, fs.ErrNotExist):
			err = e
		case !bytes.Equal(cur, old):
			err = fmt.Errorf("%s: %w", path, errChanged)
		}
	}
	if err == nil && backup {
		err = os.WriteFile(path+".bak", old, 0o600)
	}
	if err == nil && backup {
		err = os.Chmod(path+".bak", 0o600) // WriteFile keeps the mode of an existing file
	}
	// os.Rename replaces an existing file on Windows too (MoveFileEx with MOVEFILE_REPLACE_EXISTING).
	// shortcut: on Windows it fails if another program holds relay.json open without delete sharing (an editor, an antivirus scan);
	// the error reaches the caller, who can retry. Retry here if that turns out to be frequent.
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

type rejectedErr struct{ err error }

func (e *rejectedErr) Error() string { return "the relay would reject this config: " + e.err.Error() }

func saveStatus(err error) int {
	if _, ok := err.(*rejectedErr); ok {
		return http.StatusBadRequest
	}
	if errors.Is(err, errChanged) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// marshal is json.Marshal without HTML escaping: "&&" or "<" in a command stay readable in relay.json.
func marshal(v any, indent string) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", indent)
	err := e.Encode(v)
	return b.Bytes(), err
}
