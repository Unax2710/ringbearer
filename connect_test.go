package main

import (
	"reflect"
	"strings"
	"testing"
)

const codexSample = `model = "x"

# my servers
[mcp_servers.obsidian]
command = "npx"
args = [
  "-y",
  "obsidian-mcp",
]
startup_timeout_sec = 30 # keep

[mcp_servers.obsidian.tools.read_file]
approval_mode = "approve"

[mcp_servers.other]
url = "http://old"

[windows]
sandbox = "unelevated"
`

func rewrite(t *testing.T, old string, remove bool, entries ...codexEntry) string {
	t.Helper()
	out, _ := rewriteCodexConfig([]byte(old), entries, remove)
	return string(out)
}

func TestRewriteCodexReplaceKeepsSubtablesAndComments(t *testing.T) {
	e := codexEntry{name: "obsidian", url: "http://127.0.0.1:8802/servers/obsidian/mcp"}
	out, stdio := rewriteCodexConfig([]byte(codexSample), []codexEntry{e}, false)
	if !reflect.DeepEqual(stdio, []string{"obsidian"}) {
		t.Fatalf("stdio = %v", stdio)
	}
	want := strings.Replace(codexSample, "command = \"npx\"\nargs = [\n  \"-y\",\n  \"obsidian-mcp\",\n]\n",
		"url = \"http://127.0.0.1:8802/servers/obsidian/mcp\"\n", 1)
	if string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
	// The other entry, tools sub-table, comments and later tables are untouched.
	for _, keep := range []string{"# my servers", "startup_timeout_sec = 30 # keep", "[mcp_servers.obsidian.tools.read_file]", "[mcp_servers.other]\nurl = \"http://old\"", "[windows]"} {
		if !strings.Contains(string(out), keep) {
			t.Errorf("lost %q", keep)
		}
	}
}

func TestRewriteCodexAddAndTokenAndIdempotent(t *testing.T) {
	e := codexEntry{name: "my server", url: "http://h/servers/my server/mcp", tokenEnv: "RINGBEARER_TOKEN"}
	once := rewrite(t, "model = \"x\"", false, e)
	want := "model = \"x\"\n\n[mcp_servers.\"my server\"]\nurl = \"http://h/servers/my server/mcp\"\nbearer_token_env_var = \"RINGBEARER_TOKEN\"\n"
	if once != want {
		t.Fatalf("got:\n%q\nwant:\n%q", once, want)
	}
	if twice := rewrite(t, once, false, e); twice != once {
		t.Fatalf("not idempotent:\n%q", twice)
	}
	if empty := rewrite(t, "", false, codexEntry{name: "a", url: "u"}); empty != "[mcp_servers.a]\nurl = \"u\"\n" {
		t.Fatalf("empty file: %q", empty)
	}
}

func TestRewriteCodexReplaceIdempotentWithSubtables(t *testing.T) {
	e := codexEntry{name: "obsidian", url: "u", tokenEnv: "RINGBEARER_TOKEN"}
	once := rewrite(t, codexSample, false, e)
	if twice := rewrite(t, once, false, e); twice != once {
		t.Fatalf("not idempotent:\n%s", twice)
	}
}

func TestRewriteCodexRemove(t *testing.T) {
	out := rewrite(t, codexSample, true, codexEntry{name: "obsidian"})
	if strings.Contains(out, "obsidian") || !strings.Contains(out, "[mcp_servers.other]") || !strings.Contains(out, "[windows]") {
		t.Fatalf("got:\n%s", out)
	}
	if same := rewrite(t, out, true, codexEntry{name: "obsidian"}); same != out {
		t.Fatal("removing twice changed the file")
	}
}

func TestRewriteCodexCRLF(t *testing.T) {
	out := rewrite(t, "a = 1\r\n", false, codexEntry{name: "n", url: "u"})
	if out != "a = 1\r\n\r\n[mcp_servers.n]\r\nurl = \"u\"\r\n" {
		t.Fatalf("got %q", out)
	}
}

func TestClaudeArgs(t *testing.T) {
	got := claudeAddArgs("obsidian", "http://127.0.0.1:8802/servers/obsidian/mcp", false)
	want := []string{"mcp", "add", "--transport", "http", "-s", "user", "obsidian", "http://127.0.0.1:8802/servers/obsidian/mcp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	got = claudeAddArgs("o", "u", true)
	if n := len(got); got[n-2] != "--header" || got[n-1] != "Authorization: Bearer ${RINGBEARER_TOKEN}" {
		t.Fatalf("got %v", got)
	}
	if !reflect.DeepEqual(claudeRemoveArgs("o"), []string{"mcp", "remove", "-s", "user", "o"}) {
		t.Fatal("remove args")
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
