package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func useDesktopFile(t *testing.T, path string) {
	prev := desktopConfigFile
	desktopConfigFile = func() (string, error) { return path, nil }
	t.Cleanup(func() { desktopConfigFile = prev })
}

func TestConnectDesktop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude_desktop_config.json")
	useDesktopFile(t, path)
	orig := `{
  "globalShortcut": "Ctrl+Space",
  "mcpServers": {
    "zeta": {"command": "npx", "args": ["zeta"]},
    "fake": {"command": "node", "args": ["old server.js"], "env": {"SECRET": "s3cr3t"}}
  },
  "alpha": {"x": "<b>"}
}`
	os.WriteFile(path, []byte(orig), 0o600)
	ri := relayInfo{names: []string{"fake", "new"}, bridge: []string{"-addr", "127.0.0.1:9000"}}
	var out bytes.Buffer
	if err := editDesktop(&out, ri, false, false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	g := string(got)
	pos := func(s string) int { return strings.Index(g, s) }
	if !(pos(`"globalShortcut"`) < pos(`"mcpServers"`) && pos(`"mcpServers"`) < pos(`"alpha"`) && pos(`"zeta"`) < pos(`"fake"`) && pos(`"fake"`) < pos(`"new"`)) {
		t.Fatalf("key order lost:\n%s", g)
	}
	if !strings.Contains(g, `"<b>"`) {
		t.Fatalf("other values must stay as they are:\n%s", g)
	}
	var doc struct{ McpServers map[string]desktopEntry }
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	want := desktopEntry{Command: exe, Args: []string{"bridge", "-addr", "127.0.0.1:9000", "fake"}}
	if !reflect.DeepEqual(doc.McpServers["fake"], want) || doc.McpServers["new"].Args[3] != "new" || doc.McpServers["zeta"].Command != "npx" {
		t.Fatalf("servers: %+v", doc.McpServers)
	}
	if bak, _ := os.ReadFile(path + ".bak"); string(bak) != orig {
		t.Fatalf("backup: %q", bak)
	}
	o := out.String()
	if !strings.Contains(o, "node with 1 argument(s) (env SECRET)") || strings.Contains(o, "old server.js") || strings.Contains(o, "s3cr3t") || !strings.Contains(o, "Start Claude Desktop again") {
		t.Fatalf("output:\n%s", o)
	}

	// Second run: nothing to do, nothing written.
	out.Reset()
	if err := editDesktop(&out, ri, false, false); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(again, got) || strings.Count(out.String(), "already connected") != 2 {
		t.Fatalf("not idempotent:\n%s", out.String())
	}

	// -remove takes out bridges only.
	out.Reset()
	if err := editDesktop(&out, relayInfo{names: []string{"fake", "zeta"}}, true, false); err != nil {
		t.Fatal(err)
	}
	doc.McpServers = nil
	got, _ = os.ReadFile(path)
	json.Unmarshal(got, &doc)
	if _, ok := doc.McpServers["fake"]; ok || doc.McpServers["zeta"].Command != "npx" || doc.McpServers["new"].Command != exe {
		t.Fatalf("remove: %+v", doc.McpServers)
	}
	// Later writes keep the first backup: it holds the user's own entries.
	if bak, _ := os.ReadFile(path + ".bak"); string(bak) != orig {
		t.Fatalf("backup replaced: %q", bak)
	}
}

func TestConnectDesktopTokenAndExe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude_desktop_config.json")
	useDesktopFile(t, path)
	var out bytes.Buffer
	// Desktop does not pass the relay's token variable on: refused, and nothing written.
	if err := editDesktop(&out, relayInfo{names: []string{"a"}, tokenEnv: defaultTokenEnv}, false, false); err == nil || !strings.Contains(err.Error(), "-token-file") {
		t.Fatalf("token from the environment: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("file written despite the refusal")
	}
	ri := relayInfo{names: []string{"a"}, tokenEnv: defaultTokenEnv, bridge: []string{"-token-file", "/t"}, exe: "/opt/rb/ringbearer"}
	if err := editDesktop(&out, ri, false, false); err != nil {
		t.Fatal(err)
	}
	var doc struct{ McpServers map[string]desktopEntry }
	got, _ := os.ReadFile(path)
	json.Unmarshal(got, &doc)
	if want := (desktopEntry{Command: "/opt/rb/ringbearer", Args: []string{"bridge", "-token-file", "/t", "a"}}); !reflect.DeepEqual(doc.McpServers["a"], want) {
		t.Fatalf("entry: %s", got)
	}
}

func TestConnectDesktopNewFile(t *testing.T) {
	dir := t.TempDir()
	useDesktopFile(t, filepath.Join(dir, "missing", "claude_desktop_config.json"))
	var out bytes.Buffer
	if err := editDesktop(&out, relayInfo{names: []string{"a"}}, false, false); err == nil {
		t.Fatal("no Claude folder: must fail")
	}
	path := filepath.Join(dir, "claude_desktop_config.json")
	useDesktopFile(t, path)
	if err := editDesktop(&out, relayInfo{names: []string{"a"}}, false, false); err != nil {
		t.Fatal(err)
	}
	var doc struct{ McpServers map[string]desktopEntry }
	got, _ := os.ReadFile(path)
	if json.Unmarshal(got, &doc) != nil || doc.McpServers["a"].Args[0] != "bridge" {
		t.Fatalf("created file: %s", got)
	}
	if _, err := os.Stat(path + ".bak"); err == nil {
		t.Fatal("no backup when there was no file")
	}
}

func TestImportDesktop(t *testing.T) {
	dir := t.TempDir()
	cfg, desk := filepath.Join(dir, "relay.json"), filepath.Join(dir, "claude_desktop_config.json")
	origCfg := `{"other": 1, "mcpServers": {"Existing": {"command": "x"}}}`
	origDesk := `{"mcpServers": {
		"existing": {"command": "y"},
		"files": {"command": "npx", "args": ["-y", "fs"], "env": {"TOKEN": "t0ps3cret"}},
		"web": {"url": "https://example.com/mcp"},
		"br": {"command": "C:\\tools\\ringbearer.exe", "args": ["bridge", "br"]},
		"bad name": {"command": "z"}}}`
	os.WriteFile(cfg, []byte(origCfg), 0o600)
	os.WriteFile(desk, []byte(origDesk), 0o600)
	var out bytes.Buffer
	if err := importDesktop(&out, desk, cfg); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Other      int
		McpServers map[string]apiServer
	}
	got, _ := os.ReadFile(cfg)
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]apiServer{"Existing": {Command: "x"}, "files": {Command: "npx", Args: []string{"-y", "fs"}, Env: map[string]string{"TOKEN": "t0ps3cret"}}}
	if doc.Other != 1 || !reflect.DeepEqual(doc.McpServers, want) {
		t.Fatalf("relay config:\n%s", got)
	}
	if bak, _ := os.ReadFile(cfg + ".bak"); string(bak) != origCfg {
		t.Fatalf("backup: %q", bak)
	}
	if d, _ := os.ReadFile(desk); string(d) != origDesk {
		t.Fatal("the Desktop file must not change")
	}
	o := out.String()
	for _, s := range []string{"imported files", "skipped existing: already", "skipped web: not a stdio", "skipped br: already a ringbearer bridge", "skipped bad name: invalid name", "${VAR}"} {
		if !strings.Contains(o, s) {
			t.Errorf("output lacks %q:\n%s", s, o)
		}
	}
	if strings.Contains(o, "t0ps3cret") {
		t.Fatal("env value printed")
	}
	out.Reset()
	if err := importDesktop(&out, desk, cfg); err != nil || !strings.Contains(out.String(), "Nothing to import") {
		t.Fatalf("second run: %v\n%s", err, out.String())
	}
}
