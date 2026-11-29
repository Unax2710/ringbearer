package main

import (
	"reflect"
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
		if got := baseURL(addr, false); got != want {
			t.Errorf("baseURL(%q) = %q, want %q", addr, got, want)
		}
	}
	if got := baseURL(":1", true); got != "https://127.0.0.1:1" {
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
