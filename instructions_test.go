package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// initInstructions opens a session and returns the instructions of its initialize result.
func initInstructions(t *testing.T, base, version string) string {
	t.Helper()
	msgs, _ := post(t, base, "", strings.Replace(initBody, "2025-06-18", version, 1))
	var r struct{ Instructions string }
	if len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &r) != nil {
		t.Fatalf("initialize %s: %v", version, msgs)
	}
	return r.Instructions
}

// The config's instructions come after the server's own, never instead of them, in initialize and in server/discover.
func TestInstructionsAppended(t *testing.T) {
	for _, c := range []struct{ name, own, extra, want string }{
		{"after the server's own", "Server text.", "Config text.", "Server text.\n\nConfig text."},
		{"alone when the server has none", "", "Config text.", "Config text."},
		{"server's own unchanged without config ones", "Server text.", "", "Server text."},
	} {
		t.Run(c.name, func(t *testing.T) {
			def := fakeDef(t)
			def.Env["RELAY_FAKE_INSTRUCTIONS"] = c.own
			def.Instructions = c.extra
			_, base := newTestServerDef(t, def)
			// A known version (echoed back) and an unknown one (the child's result as is).
			for _, v := range []string{"2025-06-18", "2099-01-01"} {
				if got := initInstructions(t, base, v); got != c.want {
					t.Errorf("initialize %s: instructions %q, want %q", v, got, c.want)
				}
			}
			msgs, _ := send(t, newModernPost(context.Background(), base, modernBody(`"d"`, "server/discover", "")))
			var d struct{ Instructions string }
			if len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &d) != nil || d.Instructions != c.want {
				t.Errorf("discover: %v, want instructions %q", msgs, c.want)
			}
		})
	}
}

// Over 2,000 characters (not bytes) the entry is refused, as any invalid one.
func TestInstructionsCap(t *testing.T) {
	def := serverDef{Command: "x", Instructions: strings.Repeat("é", maxInstructions)}
	if err := checkDef("ok", def); err != nil {
		t.Fatalf("%d characters: %v", maxInstructions, err)
	}
	def.Instructions += "é"
	if err := checkDef("ok", def); err == nil || !strings.Contains(err.Error(), "2001 characters") {
		t.Fatalf("%d characters: %v", maxInstructions+1, err)
	}
	cfg := filepath.Join(t.TempDir(), "relay.json")
	os.WriteFile(cfg, mustJSON(map[string]any{"mcpServers": map[string]any{"long": def, "short": serverDef{Command: "x"}}}), 0o600)
	defs, invalid, _, err := readConfig(cfg)
	if err != nil || !invalid["long"] || defs["short"].Command != "x" {
		t.Fatalf("config with an entry over the cap: %v, invalid %v, defs %v", err, invalid, defs)
	}
}

// A config change that only touches instructions does not restart the child: new sessions get the new text,
// the open ones keep going with the same child.
func TestInstructionsReloadKeepsChild(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // the fake entry references ${HOME}, which Windows runners do not set: its child would not start
	base, cfg, reg := configRelay(t, false)
	s := reg.get("fake")
	open := newSession(t, base)
	before := s.status()
	doc := readJSONFile(t, cfg)
	doc["mcpServers"].(map[string]any)["fake"].(map[string]any)["instructions"] = "Config text."
	if err := os.WriteFile(cfg, mustJSON(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reg.reload(); err != nil {
		t.Fatal(err)
	}
	if got := initInstructions(t, base, "2025-06-18"); got != "Config text." {
		t.Errorf("new session after the reload: instructions %q", got)
	}
	if st := s.status(); st.Pid != before.Pid || st.Restarts != before.Restarts {
		t.Errorf("an instructions-only change restarted the child: %+v, before %+v", st, before)
	}
	if st := childState(t, base, open); st.Inits != 1 || st.Pid != before.Pid {
		t.Errorf("open session after the reload: %+v", st)
	}
}

// The dashboard's PUT writes instructions, refuses them over the cap, and removes the key when they are emptied.
func TestInstructionsPut(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // as in TestInstructionsReloadKeepsChild
	base, cfg, reg := configRelay(t, false)
	s := reg.get("fake")
	pid := waitPid(t, s, 0)
	restarts := s.status().Restarts
	_, body := do(t, base, call{method: "GET", path: "/admin/config"})
	var got struct{ Servers map[string]apiServer }
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	def := got.Servers["fake"] // env comes back redacted: PUT as is, it keeps the current values
	put := func(d apiServer) (int, string) {
		t.Helper()
		resp, body := do(t, base, call{method: "PUT", path: "/admin/config/servers/fake", body: string(mustJSON(d)), hdr: xrb})
		return resp.StatusCode, body
	}
	fake := func() map[string]any {
		return readJSONFile(t, cfg)["mcpServers"].(map[string]any)["fake"].(map[string]any)
	}

	def.Instructions = strings.Repeat("a", maxInstructions+1)
	if code, body := put(def); code != 400 || !strings.Contains(body, "over the limit") {
		t.Errorf("PUT over the cap: %d %s", code, body)
	}
	if _, ok := fake()["instructions"]; ok {
		t.Error("a refused PUT wrote instructions")
	}

	def.Instructions = "Config text."
	if code, body := put(def); code != 200 {
		t.Fatalf("PUT: %d %s", code, body)
	}
	if v := fake()["instructions"]; v != "Config text." {
		t.Errorf("instructions in the file: %v", v)
	}
	if _, body := do(t, base, call{method: "GET", path: "/admin/config"}); !strings.Contains(body, `"instructions":"Config text."`) {
		t.Errorf("GET after the PUT: %s", body)
	}
	if got := initInstructions(t, base, "2025-06-18"); got != "Config text." {
		t.Errorf("new session after the PUT: instructions %q", got)
	}
	if st := s.status(); st.Pid != pid || st.Restarts != restarts {
		t.Errorf("an instructions-only PUT restarted the child: pid %d -> %+v", pid, st)
	}

	def.Instructions = ""
	if code, body := put(def); code != 200 {
		t.Fatalf("PUT without instructions: %d %s", code, body)
	}
	if v, ok := fake()["instructions"]; ok {
		t.Errorf("emptied instructions still in the file: %v", v)
	}
	if got := initInstructions(t, base, "2025-06-18"); got != "" {
		t.Errorf("new session after emptying: instructions %q", got)
	}
}
