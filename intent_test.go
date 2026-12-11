package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// toolProps returns each listed tool's inputSchema.properties, by tool name.
func toolProps(t *testing.T, result json.RawMessage) map[string]map[string]json.RawMessage {
	t.Helper()
	var r struct {
		Tools []struct {
			Name        string
			InputSchema struct{ Properties map[string]json.RawMessage }
		}
	}
	if err := json.Unmarshal(result, &r); err != nil {
		t.Fatalf("tools/list result: %v", err)
	}
	out := map[string]map[string]json.RawMessage{}
	for _, tl := range r.Tools {
		out[tl.Name] = tl.InputSchema.Properties
	}
	return out
}

func intentServer(t *testing.T, edit func(*serverDef)) (*server, string) {
	def := fakeDef(t)
	def.Env["RELAY_FAKE_OWN_INTENT"] = "1"
	if edit != nil {
		edit(&def)
	}
	return newTestServerDef(t, def)
}

// tools/list: every tool gets intent last in its properties (the others keep their order), a tool without properties gets
// them, a tool with its own intent keeps it. The cache keeps the server's list as it was.
func TestIntentToolsList(t *testing.T) {
	s, base := intentServer(t, nil)
	a := newSession(t, base)
	msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if len(msgs) != 1 {
		t.Fatalf("tools/list: %v", msgs)
	}
	res := msgs[0]["result"]
	if !strings.Contains(string(res), `"properties":{"seconds":{"type":"number"},"intent":`+string(intentProperty)+`}`) {
		t.Fatalf("sleep: intent not added last: %s", res)
	}
	p := toolProps(t, res)
	if string(p["bare"]["intent"]) != string(intentProperty) || len(p["bare"]) != 1 {
		t.Errorf("bare: %v", p["bare"])
	}
	if string(p["own"]["intent"]) != `{"type":"integer"}` {
		t.Errorf("own: its intent must be kept: %v", p["own"])
	}
	s.mu.Lock()
	cached := string(s.listCache["tools/list"])
	s.mu.Unlock()
	if cached == "" || strings.Contains(cached, intentDescription) {
		t.Errorf("listCache must hold the server's list unchanged: %s", cached)
	}
	n := len(`,"intent":`) + len(intentProperty)
	t.Logf("intent adds %d bytes to each tool of tools/list (about %d tokens at bytes / 4)", n, n/4)
}

// tools/call: the server never sees intent; the activity keeps it as text, 200 characters at most, whatever its type.
// A tool with its own intent argument gets it, and nothing is recorded.
func TestIntentCall(t *testing.T) {
	_, base := intentServer(t, nil)
	_, sess := post(t, base, "", strings.Replace(initBody, `"name":"test"`, `"name":"intentC"`, 1))
	post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`) // tells the relay that own has its own intent
	seq0 := lastSeq()
	long := strings.Repeat("é", 300)
	cases := []struct{ tool, args, child, intent string }{
		{"sleep", `{"seconds":0,"intent":"check VAT of invoice 3640"}`, `{"seconds":0}`, "check VAT of invoice 3640"},
		{"sleep", `{"intent":{"a":1},"seconds":0}`, `{"seconds":0}`, `{"a":1}`},
		{"sleep", `{"seconds":0,"intent":42}`, `{"seconds":0}`, "42"},
		{"sleep", `{"seconds":0,"intent":"` + long + `"}`, `{"seconds":0}`, strings.Repeat("é", 200)},
		{"sleep", `{"seconds":0}`, `{"seconds":0}`, ""},
		{"own", `{"intent":7}`, `{"intent":7}`, ""},
	}
	for i, c := range cases {
		msgs, _ := post(t, base, sess, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, i+2, c.tool, c.args))
		if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "finished after "+strings.ReplaceAll(c.child, `"`, `\"`)+`"`) {
			t.Errorf("%s %s: the server must get %s, got %v", c.tool, c.args, c.child, msgs)
		}
	}
	calls := callsOf(t, base, seq0, "intentC", len(cases))
	for i, c := range cases {
		if calls[i].Intent != c.intent {
			t.Errorf("%s %s: intent %q, want %q", c.tool, c.args, calls[i].Intent, c.intent)
		}
		if calls[i].Status != "ok" || calls[i].Name != c.tool {
			t.Errorf("call %d: %+v", i, calls[i])
		}
	}
	if n := utf8.RuneCountInString(calls[3].Intent); n != 200 {
		t.Errorf("a long intent keeps 200 characters, not %d", n)
	}
}

// "intent": "off" adds nothing and records nothing. A call's intent reaches the server unchanged while the relay has not
// seen the tool's list; once it has, an intent the tool does not declare is removed (a client may hold a list from before
// the switch). intentExclude leaves its tools out only.
func TestIntentOffAndExclude(t *testing.T) {
	_, base := intentServer(t, func(d *serverDef) { d.Intent = "off" })
	_, a := post(t, base, "", strings.Replace(initBody, `"name":"test"`, `"name":"intentO"`, 1))
	seq0 := lastSeq()
	call := func(id int, want string) {
		t.Helper()
		msgs, _ := post(t, base, a, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":0,"intent":"x"}}}`, id))
		if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "finished after "+strings.ReplaceAll(want, `"`, `\"`)+`"`) {
			t.Fatalf("call %d: the server must get %s: %v", id, want, msgs)
		}
	}
	call(1, `{"seconds":0,"intent":"x"}`) // no list seen yet
	msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if len(msgs) != 1 || strings.Contains(string(msgs[0]["result"]), intentDescription) {
		t.Fatalf("off: no intent expected: %v", msgs)
	}
	call(3, `{"seconds":0}`)
	for _, c := range callsOf(t, base, seq0, "intentO", 3) {
		if c.Intent != "" {
			t.Fatalf("off: nothing recorded, got %+v", c)
		}
	}

	_, base = intentServer(t, func(d *serverDef) { d.IntentExclude = []string{"sleep"} })
	a = newSession(t, base)
	msgs, _ = post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if len(msgs) != 1 {
		t.Fatalf("tools/list: %v", msgs)
	}
	p := toolProps(t, msgs[0]["result"])
	if _, ok := p["sleep"]["intent"]; ok || string(p["bare"]["intent"]) != string(intentProperty) {
		t.Fatalf("exclude: sleep %v, bare %v", p["sleep"], p["bare"])
	}
}

// The intent is removed before argsHash: two calls that differ only by it are still duplicates.
func TestIntentArgsHash(t *testing.T) {
	s := newServer("x", serverDef{Command: "c"}, io.Discard)
	m := msg{"params": json.RawMessage(`{"name":"q","arguments":{"sql":"select 1","intent":"why"}}`)}
	if got := s.takeIntent(m); got != "why" {
		t.Fatalf("intent %q", got)
	}
	salt := []byte("salt")
	if argsHash(salt, m["params"]) != argsHash(salt, json.RawMessage(`{"name":"q","arguments":{"sql":"select 1"}}`)) {
		t.Fatalf("argsHash differs: %s", m["params"])
	}
	for _, p := range []string{`{"name":"q"}`, `{"name":"q","arguments":null}`, `not json`} {
		if got := s.takeIntent(msg{"params": json.RawMessage(p)}); got != "" {
			t.Errorf("%s: intent %q", p, got)
		}
	}
}

// A read-only call replayed after a crash keeps its intent on both rows, and the restarted server does not see it either.
func TestIntentReplay(t *testing.T) {
	def := fakeDef(t)
	def.Env["RELAY_FAKE_CRASH_DIR"] = t.TempDir()
	_, base := newTestServerDef(t, def)
	_, sess := post(t, base, "", strings.Replace(initBody, `"name":"test"`, `"name":"intentR"`, 1))
	post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	seq0 := lastSeq()
	msgs, _ := post(t, base, sess, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"look","arguments":{"intent":"read again"}}}`)
	if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), `finished after {}`) {
		t.Fatalf("look: %v", msgs)
	}
	calls := callsOf(t, base, seq0, "intentR", 2)
	if calls[0].Status != "replayed" || calls[1].Status != "ok" || calls[0].Intent != "read again" || calls[1].Intent != "read again" {
		t.Fatalf("activity: %+v", calls)
	}
}

// The analysis counts the intents of a tool, and of each error group.
func TestIntentAnalysis(t *testing.T) {
	dir := t.TempDir()
	at := localTime(t, "2026-06-10 10:00")
	call := func(intent, status, text string) callRecord {
		return callRecord{Time: at, Client: "cc", Server: "db", Method: "tools/call", Name: "run_select", Status: status, ErrorText: text, Intent: intent}
	}
	vat := "check VAT of invoice 3640"
	writeDay(t, dir, "2026-06-10", call(vat, "ok", ""), call(vat, "ok", ""), call(vat, "ok", ""), call("list agencies", "ok", ""),
		call("", "ok", ""), call(vat, "tool error", "boom"), call(vat, "tool error", "boom"), call("", "tool error", "boom"))
	now := localTime(t, "2026-06-10 15:00")
	d, err := (&statsCache{}).tool(dir, now, "7d", "", toolKey{"db", "tools/call", "run_select"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []errorCount{{vat, 5}, {"list agencies", 1}}; !slices.Equal(d.Intents, want) {
		t.Errorf("tool intents %v, want %v", d.Intents, want)
	}
	if want := []errorCount{{"boom", 3}}; !slices.Equal(d.Errors, want) {
		t.Errorf("tool errors %v, want %v", d.Errors, want)
	}
	w, err := rangeWindow("2026-06-10", "2026-06-10", now)
	if err != nil {
		t.Fatal(err)
	}
	r := errorsOf(dir, w, "", 60)
	if len(r.Groups) != 1 || !slices.Equal(r.Groups[0].Intents, []errorCount{{vat, 2}}) {
		t.Fatalf("error groups: %+v", r.Groups)
	}
}

// intent is "on", "off" or absent; neither it nor intentExclude restarts the child.
func TestIntentConfig(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "on": true, "off": true, "Off": false, "no": false} {
		if err := checkDef("x", serverDef{Command: "c", Intent: v}); (err == nil) != ok {
			t.Errorf("intent %q: error %v, valid expected %v", v, err, ok)
		}
	}
	if !sameChild(serverDef{Command: "c"}, serverDef{Command: "c", Intent: "off", IntentExclude: []string{"q"}}) {
		t.Error("intent changed the child")
	}
	if !(serverDef{}).intentOn("q") || (serverDef{Intent: "off"}).intentOn("q") || (serverDef{IntentExclude: []string{"q"}}).intentOn("q") {
		t.Error("intentOn")
	}
}
