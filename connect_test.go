package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestClaudeArgs(t *testing.T) {
	got := claudeAddArgs("obsidian", "http://127.0.0.1:8802/servers/obsidian/mcp", "")
	want := []string{"mcp", "add", "--transport", "http", "-s", "user", "obsidian", "http://127.0.0.1:8802/servers/obsidian/mcp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	got = claudeAddArgs("o", "u", "MY_TOKEN")
	if n := len(got); got[n-2] != "--header" || got[n-1] != "Authorization: Bearer ${MY_TOKEN}" {
		t.Fatalf("got %v", got)
	}
	if !reflect.DeepEqual(claudeRemoveArgs("o"), []string{"mcp", "remove", "-s", "user", "o"}) {
		t.Fatal("remove args")
	}
}

func TestCodexArgs(t *testing.T) {
	if got := codexAddArgs("o", "u", ""); !reflect.DeepEqual(got, []string{"mcp", "add", "o", "--url", "u"}) {
		t.Fatalf("got %v", got)
	}
	got := codexAddArgs("o", "u", "RINGBEARER_TOKEN")
	if n := len(got); got[n-2] != "--bearer-token-env-var" || got[n-1] != "RINGBEARER_TOKEN" {
		t.Fatalf("got %v", got)
	}
}

func TestURLEscapesName(t *testing.T) {
	ri := relayInfo{base: "http://127.0.0.1:8802"}
	if got := ri.url("my server"); got != "http://127.0.0.1:8802/servers/my%20server/mcp" {
		t.Fatalf("got %q", got)
	}
}

func TestNotFound(t *testing.T) {
	for _, s := range []string{`No MCP server named "x" in user scope`, "No MCP server found with name: x", "No MCP server named 'x' found."} {
		if !notFound(s) {
			t.Errorf("not matched: %q", s)
		}
	}
	if notFound("permission denied") {
		t.Error("false positive")
	}
}

func TestBaseURLAndFlagValue(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:8802": "http://127.0.0.1:8802",
		"0.0.0.0:9000":   "http://127.0.0.1:9000",
		":9000":          "http://127.0.0.1:9000",
		"[::]:9000":      "http://127.0.0.1:9000",
		"10.0.0.5:9000":  "http://10.0.0.5:9000",
	} {
		if got := baseURL(options{addr: addr}); got != want {
			t.Errorf("baseURL(%q) = %q, want %q", addr, got, want)
		}
	}
	if got := baseURL(options{addr: ":1", tlsCert: "c"}); got != "https://127.0.0.1:1" {
		t.Errorf("tls: %q", got)
	}
	args := []string{"-addr", ":1", "--token-file=/t", "-tls-cert", "c"}
	if v, ok := flagValue(args, "token-file"); !ok || v != "/t" {
		t.Errorf("token-file = %q %v", v, ok)
	}
	if v, ok := flagValue(args, "addr"); !ok || v != ":1" {
		t.Errorf("addr = %q %v", v, ok)
	}
	if _, ok := flagValue(args, "token-env"); ok {
		t.Error("token-env should be absent")
	}
}

func TestParseCodexListAndMatches(t *testing.T) {
	raw := []byte(`[{"name":"x","transport":{"type":"stdio","command":"npx"}},
	{"name":"a","transport":{"type":"streamable_http","url":"http://h/a","bearer_token_env_var":"TOK"}},
	{"name":"b","transport":{"type":"streamable_http","url":"http://h/b","bearer_token_env_var":null}}]`)
	m := parseCodexList(raw)
	for _, c := range []struct {
		name, url, tok string
		want           bool
	}{
		{"a", "http://h/a", "TOK", true},
		{"a", "http://h/a", "", false},        // token variable differs
		{"a", "http://other/a", "TOK", false}, // URL differs
		{"b", "http://h/b", "", true},
		{"x", "http://h/x", "", false}, // stdio entry
		{"missing", "u", "", false},
	} {
		if got := m[c.name].matches(c.url, c.tok); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
	if len(parseCodexList([]byte("not json"))) != 0 {
		t.Error("garbage must give an empty list")
	}
}

func TestClaudeConnected(t *testing.T) {
	plain := "obsidian:\n  Scope: User config (available in all your projects)\n  Status: ok\n  Type: http\n  URL: http://h/o\n"
	withAuth := plain + "  Headers:\n    Authorization: Bearer ${TOK}\n"
	if !claudeConnected(plain, "http://h/o", "") || claudeConnected(plain, "http://h/o", "TOK") {
		t.Error("plain entry")
	}
	if !claudeConnected(withAuth, "http://h/o", "TOK") || claudeConnected(withAuth, "http://h/o", "") || claudeConnected(withAuth, "http://h/o", "OTHER") {
		t.Error("entry with header")
	}
	if claudeConnected(plain, "http://h/other", "") || claudeConnected(strings.Replace(plain, "User config", "Local config", 1), "http://h/o", "") {
		t.Error("url or scope differs")
	}
	if claudeConnected(strings.Replace(plain, "Type: http", "Type: stdio", 1), "http://h/o", "") {
		t.Error("stdio")
	}
}
