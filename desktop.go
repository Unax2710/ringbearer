package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
)

// desktopConfigFile is Claude Desktop's config file; a var so tests point it to a temp file.
var desktopConfigFile = func() (string, error) {
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return "", errors.New("no Claude Desktop on this OS: it exists only on Windows, macOS and Linux")
	}
	// %APPDATA%, ~/Library/Application Support, ~/.config (or $XDG_CONFIG_HOME), as in the MCP docs.
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "Claude", "claude_desktop_config.json"), err
}

// desktopEntry is a server of claude_desktop_config.json.
type desktopEntry struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
}

// isBridge: an entry that already goes through a ringbearer (any copy): imported into the relay, it would call the relay itself.
func isBridge(command string, args []string) bool {
	base := strings.TrimSuffix(strings.ToLower(command[strings.LastIndexAny(command, `/\`)+1:]), ".exe") // either separator, whatever the OS
	return base == "ringbearer" && len(args) > 0 && args[0] == "bridge"
}

// connectDesktop points Claude Desktop's entries at the relay through `ringbearer bridge`: Desktop only
// launches stdio servers. The file is edited in place: other keys, other servers and key order are kept.
func connectDesktop(w io.Writer, ri relayInfo, remove, dry bool) int {
	if err := editDesktop(w, ri, remove, dry); err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer:", err)
		return 1
	}
	return 0
}

func editDesktop(w io.Writer, ri relayInfo, remove, dry bool) error {
	path, err := desktopConfigFile()
	if err != nil {
		return err
	}
	// Claude Desktop passes only a few of its own environment variables to its servers: a token must come from a file.
	if !remove && ri.tokenEnv != "" && !contains(ri.bridge, "-token-file") {
		return errors.New("the relay takes its token from an environment variable, which Claude Desktop does not pass on to its servers.\n" +
			"Install the relay with -token-file <path> (the bridge then reads the same file), then run connect desktop again")
	}
	// The registered relay binary rather than this one, which may be a download or a versioned package path.
	exe := ri.exe
	if exe == "" {
		if exe, err = os.Executable(); err != nil {
			return err
		}
	}
	old, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, e := os.Stat(filepath.Dir(path)); e != nil {
			return fmt.Errorf("%s not found: is Claude Desktop installed? Start it once, then retry", filepath.Dir(path))
		}
		old, err = nil, nil
	}
	if err != nil {
		return err
	}
	top, err := objectFields(old)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	i := slices.IndexFunc(top, func(f field) bool { return f.key == "mcpServers" })
	if i < 0 {
		top, i = append(top, field{"mcpServers", json.RawMessage("{}")}), len(top)
	}
	servers, err := objectFields(top[i].val)
	if err != nil {
		return fmt.Errorf("%s: mcpServers: %w", path, err)
	}
	changed := false
	for _, n := range ri.names {
		j := slices.IndexFunc(servers, func(f field) bool { return f.key == n })
		var cur desktopEntry
		if j >= 0 {
			json.Unmarshal(servers[j].val, &cur)
		}
		if remove {
			switch {
			case j < 0:
			case !isBridge(cur.Command, cur.Args) && !(cur.Command == exe && len(cur.Args) > 0 && cur.Args[0] == "bridge"):
				fmt.Fprintf(w, "%s: not a ringbearer bridge, left alone.\n", n)
			default:
				servers, changed = slices.Delete(servers, j, j+1), true
				fmt.Fprintln(w, "removed:", n)
			}
			continue
		}
		entry, _ := marshal(desktopEntry{Command: exe, Args: append(append([]string{"bridge"}, ri.bridge...), n)}, "")
		if j < 0 {
			servers = append(servers, field{n, entry})
			fmt.Fprintln(w, "connected:", n)
		} else if sameJSON(servers[j].val, entry) {
			fmt.Fprintln(w, "already connected:", n)
			continue
		} else {
			// What Desktop ran before. Arguments, env values and URLs may hold secrets: only the command is shown, the rest is in the .bak.
			was := "a url entry"
			if cur.Command != "" {
				was = fmt.Sprintf("%s with %d argument(s)", cur.Command, len(cur.Args))
			}
			if len(cur.Env) > 0 {
				keys := make([]string, 0, len(cur.Env))
				for k := range cur.Env {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				was += " (env " + strings.Join(keys, ", ") + ")"
			}
			fmt.Fprintf(w, "%s: replacing Claude Desktop's entry: %s\n", n, was)
			servers[j].val = entry
		}
		changed = true
	}
	if !changed {
		fmt.Fprintln(w, "Claude Desktop is up to date.")
		return nil
	}
	if dry {
		fmt.Fprintf(w, "dry run: %s not written.\n", path)
		return nil
	}
	top[i].val = encodeFields(servers)
	var out bytes.Buffer
	if err := json.Indent(&out, encodeFields(top), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	// The first backup holds the user's own entries: a later run must not replace it with bridges.
	backup := old != nil && !fileExists(path+".bak")
	if err := replaceFile(path, old, backup, out.Bytes(), nil); err != nil {
		return err
	}
	switch {
	case backup:
		fmt.Fprintf(w, "previous file kept as %s.bak\n", path)
	case old != nil:
		fmt.Fprintf(w, "%s.bak, from an earlier run, left as it was\n", path)
	}
	fmt.Fprintln(w, "Start Claude Desktop again to apply (if it was running, quit it from the tray or menu bar: closing the window is not enough).")
	return nil
}

func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// field is one member of a JSON object, kept in file order.
type field struct {
	key string
	val json.RawMessage
}

// objectFields reads a JSON object keeping its key order; empty or null is an empty object.
func objectFields(raw []byte) ([]field, error) {
	if t := bytes.TrimSpace(raw); len(t) == 0 || string(t) == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var out []field
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, field{k.(string), v})
	}
	_, err := dec.Token()
	return out, err
}

// encodeFields writes the object compact; values are copied as they are (no HTML escaping added).
func encodeFields(fs []field) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fs {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := marshal(f.key, "")
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// importCmd copies Claude Desktop's own stdio servers into the relay config, so that
// `connect desktop` and `connect claude|codex` then give every client the same servers, each run once.
func importCmd(args []string) int {
	if len(args) != 1 || args[0] != "desktop" {
		fmt.Fprintln(os.Stderr, "usage: ringbearer import desktop")
		return 2
	}
	ri, err := loadRelayInfo()
	if err == nil && ri.readOnly {
		err = errors.New("the relay runs with -read-only-config: its config cannot be changed")
	}
	var path string
	if err == nil {
		path, err = desktopConfigFile()
	}
	if err == nil {
		err = importDesktop(os.Stdout, path, ri.cfgPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ringbearer:", err)
		return 1
	}
	return 0
}

// taken: names must differ by more than case (log files would collide on Windows and macOS), as in the config API.
func taken(servers map[string]json.RawMessage, name string) bool {
	for n := range servers {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// importDesktop adds to the relay config each stdio server of the Desktop file whose name it does not have.
// The Desktop file is not modified. Same checks, .bak and atomic write as the dashboard's config API.
func importDesktop(w io.Writer, deskPath, cfgPath string) error {
	_, _, desk, err := readConfigDoc(deskPath)
	if err != nil {
		return err
	}
	old, top, servers, err := readConfigDoc(cfgPath)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(desk))
	for n := range desk {
		names = append(names, n)
	}
	sort.Strings(names)
	added, withEnv := 0, false
	for _, n := range names {
		var e desktopEntry
		reason := ""
		switch {
		case json.Unmarshal(desk[n], &e) != nil:
			reason = "not a server definition"
		case taken(servers, n):
			reason = "already in the relay config"
		case isBridge(e.Command, e.Args):
			reason = "already a ringbearer bridge"
		case e.Command == "":
			reason = "not a stdio server (url entry): Claude Desktop does not run it"
		default:
			if err := (apiServer{Command: e.Command, Args: e.Args, Env: e.Env}).validate(n); err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			fmt.Fprintf(w, "skipped %s: %s\n", n, reason)
			continue
		}
		servers[n], _ = marshal(apiServer{Command: e.Command, Args: e.Args, Env: e.Env}, "")
		added++
		withEnv = withEnv || len(e.Env) > 0
		fmt.Fprintln(w, "imported", n)
	}
	if added == 0 {
		fmt.Fprintln(w, "Nothing to import.")
		return nil
	}
	if err := saveConfig(&registry{cfgPath: cfgPath}, "", old, top, servers); err != nil {
		return err
	}
	fmt.Fprintf(w, "%d server(s) added to %s (previous file kept as .bak); the relay starts them within a few seconds.\n", added, cfgPath)
	if withEnv {
		fmt.Fprintln(w, "env values were copied as they are: to keep secrets out of relay.json, replace them with ${VAR} and set VAR in the relay's environment.")
	}
	fmt.Fprintln(w, "Next: ringbearer connect desktop, then ringbearer connect claude (or codex).")
	return nil
}
