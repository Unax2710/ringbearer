package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// configRelay runs a relay on a temp relay.json whose "fake" server is the fake child.
func configRelay(t *testing.T, readOnly bool) (base, cfg string, reg *registry) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg = filepath.Join(dir, "relay.json")
	doc := map[string]any{"other": map[string]any{"keep": true}, "mcpServers": map[string]any{"fake": map[string]any{
		"command": exe, "args": []string{"--key=argval"}, "type": "stdio", "custom": []int{1, 2},
		"env": map[string]string{"RELAY_FAKE_CHILD": "1", "TOKEN": "s3cret", "REF": "${HOME}", "MIX": "a${HOME}"}}}}
	if err := os.WriteFile(cfg, mustJSON(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(cfg+".bak", nil, 0o644) // an older, readable backup must not stay readable
	// Not t.TempDir: the relay never closes its log files, and Windows can't remove an open file.
	logDir, err := os.MkdirTemp("", "ringbearer-test")
	if err != nil {
		t.Fatal(err)
	}
	reg = &registry{cfgPath: cfg, logDir: logDir, servers: map[string]*server{}, started: time.Now(), readOnlyConfig: readOnly}
	if err := reg.reload(); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newMux(reg, newGuard(defaultAddr, nil, "")))
	t.Cleanup(func() {
		ts.Close()
		for _, s := range reg.list() {
			s.stop()
		}
		os.RemoveAll(logDir)
	})
	return ts.URL, cfg, reg
}

var xrb = map[string]string{"X-Ringbearer": "1"}

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	var v map[string]any
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s is not valid JSON: %v\n%s", path, err, raw)
	}
	return v
}

func TestConfigAPI(t *testing.T) {
	base, cfg, reg := configRelay(t, false)
	exe, _ := os.Executable()
	orig, _ := os.ReadFile(cfg)

	// GET: literal env values are redacted, a lone ${VAR} is not.
	resp, body := do(t, base, call{method: "GET", path: "/admin/config"})
	var got struct {
		Path     string
		ReadOnly bool
		Servers  map[string]apiServer
	}
	json.Unmarshal([]byte(body), &got)
	env := got.Servers["fake"].Env
	if resp.StatusCode != 200 || got.Path != cfg || got.ReadOnly || strings.Contains(body, "s3cret") ||
		env["TOKEN"] != redacted || env["RELAY_FAKE_CHILD"] != redacted || env["MIX"] != redacted || env["REF"] != "${HOME}" ||
		got.Servers["fake"].Args[0] != "--key=argval" {
		t.Fatalf("GET config: %d %s", resp.StatusCode, body)
	}

	// Validation errors: 400, file untouched.
	for _, c := range []struct{ name, body, want string }{
		{"relay", `{"command":"x"}`, "reserved"},
		{"Relay", `{"command":"x"}`, "reserved"},
		{"FAKE", `{"command":"x"}`, "differ by more than case"},
		{"ok", `{"command":"x","idleTimeout":"500ms"}`, "at least 1s"},
		{"ok", `{"command":"x"} {}`, "unexpected data"},
		{"ok", `{"command":"x"}}`, "unexpected data"},
		{".x", `{"command":"x"}`, "invalid name"},
		{strings.Repeat("a", 65), `{"command":"x"}`, "invalid name"},
		{"ok", `{"command":" "}`, "command is required"},
		{"ok", `{"command":"x","idleTimeout":"soon"}`, "idleTimeout"},
		{"ok", `{"command":"x","args":"a"}`, "invalid server definition"},
		{"ok", `{"command":"x","env":{"A":1}}`, "invalid server definition"},
		{"ok", `{"command":"x","comand":"y"}`, "unknown field"},
		{"ok", `{"command":"x","env":{"A=B":"1"}}`, "invalid env variable name"},
		{"ok", `{"command":"x","env":{"NEW":"__redacted__"}}`, "no current value"},
		{"fake", `{"command":"x","env":{"NOPE":"__redacted__"}}`, "no current value"},
	} {
		resp, body := do(t, base, call{method: "PUT", path: "/admin/config/servers/" + c.name, body: c.body, hdr: xrb})
		if resp.StatusCode != 400 || !strings.Contains(body, c.want) {
			t.Errorf("PUT %s %s: %d %s", c.name, c.body, resp.StatusCode, body)
		}
	}
	if now, _ := os.ReadFile(cfg); string(now) != string(orig) {
		t.Fatal("a rejected PUT changed the file")
	}

	if resp, body := do(t, base, call{method: "PUT", path: "/admin/config/servers/fake", body: `{"command":"x"}`,
		hdr: map[string]string{"X-Ringbearer": "1", "If-None-Match": "*"}}); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("Add over an existing server: %d %s", resp.StatusCode, body)
	}
	if now, _ := os.ReadFile(cfg); string(now) != string(orig) {
		t.Fatal("a rejected PUT changed the file")
	}

	// The guard still applies.
	if resp, _ := do(t, base, call{method: "PUT", path: "/admin/config/servers/x", body: `{"command":"x"}`}); resp.StatusCode != 403 {
		t.Errorf("PUT without X-Ringbearer: %d", resp.StatusCode)
	}
	if resp, _ := do(t, base, call{method: "DELETE", path: "/admin/config/servers/fake"}); resp.StatusCode != 403 {
		t.Errorf("DELETE without X-Ringbearer: %d", resp.StatusCode)
	}

	// Edit: the sentinel keeps the current value, unknown fields and top-level keys survive, args are cleared.
	edit := mustJSON(apiServer{Command: exe, Env: map[string]string{"RELAY_FAKE_CHILD": redacted, "TOKEN": redacted, "NEW": "a&&b<c>"}, IdleTimeout: "15m"})
	resp, body = do(t, base, call{method: "PUT", path: "/admin/config/servers/fake", body: string(edit), hdr: xrb})
	if resp.StatusCode != 200 || !strings.Contains(body, `"name":"fake"`) {
		t.Fatalf("PUT edit: %d %s", resp.StatusCode, body)
	}
	doc := readJSONFile(t, cfg)
	fake := doc["mcpServers"].(map[string]any)["fake"].(map[string]any)
	fenv := fake["env"].(map[string]any)
	if doc["other"] == nil || fake["type"] != "stdio" || fake["custom"] == nil || fake["args"] != nil || fake["idleTimeout"] != "15m" ||
		fenv["TOKEN"] != "s3cret" || fenv["RELAY_FAKE_CHILD"] != "1" || fenv["REF"] != nil || fenv["NEW"] != "a&&b<c>" {
		t.Fatalf("edited file: %v", doc)
	}
	raw, _ := os.ReadFile(cfg)
	if !strings.Contains(string(raw), "\n  \"mcpServers\": {\n    \"fake\": {") || !strings.Contains(string(raw), `"a&&b<c>"`) {
		t.Errorf("not indented with 2 spaces or HTML-escaped:\n%s", raw)
	}
	if bak, _ := os.ReadFile(cfg + ".bak"); string(bak) != string(orig) {
		t.Errorf("backup is not the previous version:\n%s", bak)
	}
	if st, _ := os.Stat(cfg + ".bak"); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("backup mode %v", st.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(cfg), "*.tmp")); len(left) > 0 {
		t.Errorf("temp files left: %v", left)
	}

	// Add, then disable: the server starts, then stops without a status.
	add := string(mustJSON(apiServer{Command: exe, Env: map[string]string{"RELAY_FAKE_CHILD": "1"}}))
	if resp, body := do(t, base, call{method: "PUT", path: "/admin/config/servers/two", body: add, hdr: xrb}); resp.StatusCode != 200 || reg.get("two") == nil {
		t.Fatalf("PUT add: %d %s", resp.StatusCode, body)
	}
	for deadline := time.Now().Add(10 * time.Second); reg.get("two").status().Pid == 0; { // stopping a server while it spawns would leave its child running
		if time.Now().After(deadline) {
			t.Fatal("two never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	off := false
	dis := string(mustJSON(apiServer{Command: exe, Env: map[string]string{"RELAY_FAKE_CHILD": "1"}, Enabled: &off}))
	if resp, body := do(t, base, call{method: "PUT", path: "/admin/config/servers/two", body: dis, hdr: xrb}); resp.StatusCode != 204 || reg.get("two") != nil {
		t.Fatalf("PUT disable: %d %s", resp.StatusCode, body)
	}
	if bak := readJSONFile(t, cfg+".bak"); bak["mcpServers"].(map[string]any)["two"] == nil {
		t.Error("backup should be the version just before the last write")
	}

	// Remove.
	if resp, body := do(t, base, call{method: "DELETE", path: "/admin/config/servers/two", hdr: xrb}); resp.StatusCode != 204 {
		t.Fatalf("DELETE: %d %s", resp.StatusCode, body)
	}
	if doc := readJSONFile(t, cfg); doc["mcpServers"].(map[string]any)["two"] != nil || doc["other"] == nil {
		t.Errorf("after DELETE: %v", doc)
	}
	if resp, _ := do(t, base, call{method: "DELETE", path: "/admin/config/servers/two", hdr: xrb}); resp.StatusCode != 404 {
		t.Errorf("DELETE unknown: %d", resp.StatusCode)
	}

	// A write the relay would refuse at its next start (another entry is broken) is not put in place.
	broken := strings.Replace(string(mustRead(t, cfg)), `"mcpServers": {`, `"mcpServers": {"bad": {"command": "x", "args": "s"},`, 1)
	if !strings.Contains(broken, `"bad"`) {
		t.Fatal("could not break the config")
	}
	os.WriteFile(cfg, []byte(broken), 0o644)
	bak := mustRead(t, cfg+".bak")
	if resp, body := do(t, base, call{method: "PUT", path: "/admin/config/servers/fake", body: add, hdr: xrb}); resp.StatusCode != 400 || !strings.Contains(body, "would reject") {
		t.Errorf("PUT next to a broken entry: %d %s", resp.StatusCode, body)
	}
	if string(mustRead(t, cfg)) != broken || string(mustRead(t, cfg+".bak")) != string(bak) {
		t.Error("a refused write changed relay.json or its backup")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConfigReadOnly(t *testing.T) {
	base, cfg, _ := configRelay(t, true)
	orig, _ := os.ReadFile(cfg)
	for _, c := range []call{
		{method: "PUT", path: "/admin/config/servers/x", body: `{"command":"x"}`, hdr: xrb},
		{method: "DELETE", path: "/admin/config/servers/fake", hdr: xrb},
	} {
		if resp, body := do(t, base, c); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "config editing disabled") {
			t.Errorf("%s: %d %s", c.method, resp.StatusCode, body)
		}
	}
	if resp, body := do(t, base, call{method: "GET", path: "/admin/config"}); resp.StatusCode != 200 || !strings.Contains(body, `"readOnly":true`) {
		t.Errorf("GET: %d %s", resp.StatusCode, body)
	}
	if now, _ := os.ReadFile(cfg); string(now) != string(orig) {
		t.Error("read-only relay changed the file")
	}
}

// Another process wrote the file since it was read: nothing is written, the backup is left alone.
func TestReplaceFileChangedMeanwhile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "relay.json")
	os.WriteFile(p, []byte("read"), 0o600)
	os.WriteFile(p+".bak", []byte("bak"), 0o600)
	old := mustRead(t, p)
	os.WriteFile(p, []byte("theirs"), 0o600)
	if err := replaceFile(p, old, true, []byte("mine"), nil); !errors.Is(err, errChanged) {
		t.Fatalf("got %v, want errChanged", err)
	}
	if string(mustRead(t, p)) != "theirs" || string(mustRead(t, p+".bak")) != "bak" {
		t.Error("the file or its backup changed")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) > 0 {
		t.Errorf("temp files left: %v", left)
	}
	if saveStatus(fmt.Errorf("x: %w", errChanged)) != http.StatusConflict {
		t.Error("the config API must answer 409")
	}
	// Unchanged since read: written, with the backup.
	if err := replaceFile(p, []byte("theirs"), true, []byte("mine"), nil); err != nil || string(mustRead(t, p)) != "mine" || string(mustRead(t, p+".bak")) != "theirs" {
		t.Errorf("unchanged file: %v", err)
	}
	// Read as missing (nil): written if still missing, refused if created meanwhile.
	n := filepath.Join(dir, "new.json")
	if err := replaceFile(n, nil, false, []byte("x"), nil); err != nil {
		t.Fatal(err)
	}
	if err := replaceFile(n, nil, false, []byte("y"), nil); !errors.Is(err, errChanged) || string(mustRead(t, n)) != "x" {
		t.Errorf("file created meanwhile: %v", err)
	}
}

// A relay.json that is a symlink (dotfiles) stays one: the target is replaced and backed up next to it.
func TestConfigSymlink(t *testing.T) {
	base, cfg, _ := configRelay(t, false)
	target := filepath.Join(t.TempDir(), "real.json")
	if err := os.Rename(cfg, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, cfg); err != nil {
		t.Skip("no symlink permission:", err) // Windows without developer mode
	}
	exe, _ := os.Executable()
	add := string(mustJSON(apiServer{Command: exe, Env: map[string]string{"RELAY_FAKE_CHILD": "1"}, Enabled: new(bool)}))
	if resp, body := do(t, base, call{method: "PUT", path: "/admin/config/servers/two", body: add, hdr: xrb}); resp.StatusCode != 204 {
		t.Fatalf("PUT: %d %s", resp.StatusCode, body)
	}
	if st, err := os.Lstat(cfg); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("relay.json is no longer a symlink: %v", err)
	}
	if readJSONFile(t, target)["mcpServers"].(map[string]any)["two"] == nil || readJSONFile(t, target+".bak")["mcpServers"] == nil {
		t.Error("target or its backup not written")
	}
}
