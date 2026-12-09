package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// dropEmpty removes the empty members at any depth, an object it empties included, and keeps all the rest byte for
// byte: key order, numbers, escapes, layout, array items.
func TestDropEmpty(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`{"a":null,"b":"","c":[],"d":{},"e":0,"f":false,"g":" ","h":[null],"i":{"j":null}}`, `{"e":0,"f":false,"g":" ","h":[null]}`},
		{`{"z":1.50,"a":12345678901234567890,"m":1e3,"n":null}`, `{"z":1.50,"a":12345678901234567890,"m":1e3}`},
		{"{\n  \"z\": 1,\n  \"a\": {\n    \"x\": null,\n    \"y\": 1.50\n  },\n  \"m\": \"\"\n}", "{\n  \"z\": 1,\n  \"a\": {\n    \"y\": 1.50\n  }\n}"},
		{`{ "a" : null , "b" : 2 }`, `{ "b" : 2 }`},
		{`[{"a":null},{"b":1,"c":[]},[],null]`, `[{},{"b":1},[],null]`},
		{`{"k\"":"v\\","e":"","s":"{}","t":"\"\""}`, `{"k\"":"v\\","s":"{}","t":"\"\""}`},
		{`{"a":null}`, `{}`},
		{" {\"a\":{\"b\":{\"c\":[]}},\"d\":true} \n", " {\"d\":true} \n"},
		{`[]`, `[]`},
		{"{\n  \"a\": 1\n}", "{\n  \"a\": 1\n}"},
	} {
		if got := string(dropEmpty([]byte(c.in))); got != c.want {
			t.Errorf("dropEmpty(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCompactJSON(t *testing.T) {
	in := "{\n  \"z\": 1.50,\n  \"a\": [ 12345678901234567890, 1e3 ],\n  \"s\": \"a  b\"\n}"
	if got := string(compactJSON([]byte(in))); got != `{"z":1.50,"a":[12345678901234567890,1e3],"s":"a  b"}` {
		t.Errorf("compactJSON: %s", got)
	}
}

// toolResponse is a tools/call response as the relay delivers it, here with <, > and & unescaped: a rebuild must
// not escape them.
func toolResponse(result string) []byte {
	return rawJSON(msg{"jsonrpc": v2, "id": json.RawMessage("1"), "result": json.RawMessage(result)})
}

// texts returns the text of each content item of a response, "" for the others.
func texts(t *testing.T, data []byte) []string {
	t.Helper()
	var r struct {
		Result struct{ Content []struct{ Type, Text string } }
	}
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range r.Result.Content {
		out = append(out, c.Text)
	}
	return out
}

// The rules on each text item that is a JSON object or array: dropEmpty (read-only tools only) then compact. observe
// measures and delivers the response byte for byte; on delivers the result. Images, other texts and
// structuredContent stay as they are.
func TestOptimizeModes(t *testing.T) {
	pretty := "{\n  \"id\": 7,\n  \"link\": \"a?b=1&c=<2>\",\n  \"note\": \"\",\n  \"tags\": []\n}"
	dropped := string(dropEmpty([]byte(pretty)))
	both := string(compactJSON([]byte(dropped)))
	result := string(rawJSON(map[string]any{
		"content": []any{
			map[string]any{"type": "text", "text": pretty},
			map[string]any{"type": "image", "data": "aGk=", "mimeType": "image/png"},
			map[string]any{"type": "text", "text": "plain  text,\n  not JSON"},
			map[string]any{"type": "text", "text": "42\n"},
		},
		"structuredContent": map[string]any{"id": 7, "note": "", "tags": []any{}, "url": "a?b=1&c=<2>"},
	}))
	data := toolResponse(result)
	n, d, b := len(pretty), len(dropped), len(both)
	for _, c := range []struct {
		name  string
		opt   optimizeDef
		tool  string
		text  string // the first item's text as delivered
		count []optCount
	}{
		{"absent: observe", optimizeDef{}, "ro", pretty, []optCount{{"dropEmpty", false, n, d}, {"compact", false, n, len(compactJSON([]byte(pretty)))}}},
		{"on", optimizeDef{Compact: "on", DropEmpty: "on"}, "ro", both, []optCount{{"dropEmpty", true, n, d}, {"compact", true, d, b}}},
		{"dropEmpty on only", optimizeDef{Compact: "off", DropEmpty: "on"}, "ro", dropped, []optCount{{"dropEmpty", true, n, d}}},
		{"compact on, dropEmpty observed on the server's text", optimizeDef{Compact: "on"}, "ro", string(compactJSON([]byte(pretty))),
			[]optCount{{"dropEmpty", false, n, d}, {"compact", true, n, len(compactJSON([]byte(pretty)))}}},
		{"not read-only: no dropEmpty", optimizeDef{Compact: "on", DropEmpty: "on"}, "rw", string(compactJSON([]byte(pretty))),
			[]optCount{{"compact", true, n, len(compactJSON([]byte(pretty)))}}},
		{"off", optimizeDef{Compact: "off", DropEmpty: "off", Spill: "on"}, "ro", pretty, nil},
	} {
		s := newServer("t", serverDef{Optimize: c.opt}, io.Discard)
		s.readOnly = map[string]bool{"ro": true}
		out, count := s.optimize(data, c.tool, true)
		if !slices.Equal(count, c.count) {
			t.Errorf("%s: counts %+v, want %+v", c.name, count, c.count)
		}
		if got := texts(t, out); !slices.Equal(got, []string{c.text, "", "plain  text,\n  not JSON", "42\n"}) {
			t.Errorf("%s: texts %q", c.name, got)
		}
		if c.text == pretty && string(out) != string(data) {
			t.Errorf("%s: response rebuilt with nothing applied:\n%s\n%s", c.name, out, data)
		}
		var r struct{ Result map[string]json.RawMessage }
		json.Unmarshal(out, &r)
		var content []map[string]json.RawMessage
		json.Unmarshal(r.Result["content"], &content)
		if c.text != pretty && len(out) >= len(data) {
			t.Errorf("%s: %d bytes, not less than %d", c.name, len(out), len(data))
		}
		if string(r.Result["structuredContent"]) != `{"id":7,"note":"","tags":[],"url":"a?b=1&c=<2>"}` || len(content) != 4 || string(content[1]["data"]) != `"aGk="` {
			t.Errorf("%s: structuredContent or image changed: %s", c.name, out)
		}
	}

	// Nothing to read: no content, content not a list, a result not an object. (isError: request never calls
	// optimize, see TestOptimizeThroughRelay.)
	s := newServer("t", serverDef{Optimize: optimizeDef{Compact: "on"}}, io.Discard)
	for _, res := range []string{`{}`, `{"content":"x"}`, `[1]`} {
		out, count := s.optimize(toolResponse(res), "x", true)
		if string(out) != string(toolResponse(res)) || count != nil {
			t.Errorf("%s: %s %+v", res, out, count)
		}
	}
}

// Through the relay: the client gets the result of the rules on, the activity records the counts and the size
// delivered. An isError result is never touched.
func TestOptimizeThroughRelay(t *testing.T) {
	def := fakeDef(t)
	def.Env["RELAY_FAKE_RAW"] = "1"
	def.Optimize = optimizeDef{Compact: "on"}
	_, base := newTestServerDef(t, def)
	sess := newSession(t, base)
	if msgs, _ := post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); len(msgs) != 1 {
		t.Fatalf("tools/list: %v", msgs)
	}
	pretty := "{\n  \"id\": 7,\n  \"note\": \"\"\n}"
	call := func(id int, tool string, result any) string {
		t.Helper()
		body := mustJSON(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": map[string]any{"result": result}}})
		msgs, _ := post(t, base, sess, string(body))
		if len(msgs) != 1 {
			t.Fatalf("tools/call %s: %v", tool, msgs)
		}
		got := texts(t, mustJSON(msgs[0]))
		if len(got) != 1 {
			t.Fatalf("tools/call %s: %v", tool, msgs)
		}
		return got[0]
	}
	text := map[string]any{"content": []any{map[string]any{"type": "text", "text": pretty}}}
	if got := call(2, "raw", text); got != `{"id":7,"note":""}` {
		t.Errorf("raw, compact on and dropEmpty observed: %q", got)
	}
	if got := call(3, "raw", map[string]any{"content": []any{map[string]any{"type": "text", "text": pretty}}, "isError": true}); got != pretty {
		t.Errorf("isError result changed: %q", got)
	}
	if got := call(4, "rawrw", text); got != `{"id":7,"note":""}` {
		t.Errorf("rawrw: %q", got)
	}
	calls, _ := activity.since(0)
	var raw []callRecord
	for _, c := range calls {
		if c.Server == "fake" && c.Method == "tools/call" && strings.HasPrefix(c.Name, "raw") {
			raw = append(raw, c)
		}
	}
	raw = raw[max(0, len(raw)-3):]
	compacted := len(`{"id":7,"note":""}`)
	want := []string{
		fmt.Sprint([]optCount{{"dropEmpty", false, len(pretty), len("{\n  \"id\": 7\n}")}, {"compact", true, len(pretty), compacted}}),
		"[]",
		fmt.Sprint([]optCount{{"compact", true, len(pretty), compacted}}),
	}
	if len(raw) != 3 {
		t.Fatalf("activity: %+v", raw)
	}
	for i, c := range raw {
		if fmt.Sprint(c.Opt) != want[i] {
			t.Errorf("call %d (%s): opt %v, want %s", i, c.Status, c.Opt, want[i])
		}
	}

	// The same through a plain JSON reply (no SSE): the client asked for application/json only.
	req := newPost(context.Background(), base, string(mustJSON(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "raw", "arguments": map[string]any{"result": text}}})))
	req.Header.Set("Mcp-Session-Id", sess)
	req.Header.Set("Accept", "application/json")
	msgs, resp := send(t, req)
	if len(msgs) != 1 || resp.Header.Get("Content-Type") != "application/json" || texts(t, mustJSON(msgs[0]))[0] != `{"id":7,"note":""}` {
		t.Errorf("plain JSON reply: %v", msgs)
	}
}

// The look before decoding: a "text" string starting, after escaped spaces, with { or [.
func TestMayHoldJSONText(t *testing.T) {
	for _, c := range []struct {
		in   string
		want bool
	}{
		{`{"text":"{}"}`, true},
		{`{"text":"\n\t [1]"}`, true},
		{`{"text":"plain"}`, false},
		{`{"text":"x {"}`, false},
		{`{"text":"plain","b":{"text":"[1]"}}`, true},
		{`{"data":"{"}`, false},
		{`{"text":"\n"}`, false},
	} {
		if got := mayHoldJSONText([]byte(c.in)); got != c.want {
			t.Errorf("%s: %v", c.in, got)
		}
	}
}

// Every rule takes off, observe, on or nothing, and spillBytes is absent or at least minSpillBytes: anything else
// leaves the entry out of relay.json.
func TestOptimizeConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.json")
	os.WriteFile(path, []byte(`{"mcpServers":{
		"good":{"command":"x","optimize":{"compact":"on","dropEmpty":"observe","spill":"off"},"spillBytes":30000},
		"none":{"command":"x"},
		"bad":{"command":"x","optimize":{"compact":"yes"}},
		"badspill":{"command":"x","optimize":{"spill":"On"}},
		"low":{"command":"x","spillBytes":100},
		"negative":{"command":"x","spillBytes":-1},
		"typo":{"command":"x","optimize":{"dropEmtpy":"on"}}}}`), 0o600)
	defs, invalid, _, err := readConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 2 || defs["good"].Optimize != (optimizeDef{Compact: "on", DropEmpty: "observe", Spill: "off"}) || defs["good"].SpillBytes != 30000 {
		t.Errorf("valid entries: %+v", defs)
	}
	for _, n := range []string{"bad", "badspill", "low", "negative", "typo"} {
		if !invalid[n] {
			t.Errorf("%s accepted", n)
		}
	}
}

var allObserve = optimizeDef{Compact: "observe", DropEmpty: "observe", Spill: "observe"}

// optimize and spillBytes are applied by the relay: changing them, or writing the defaults out, is the same child.
func TestSameChildOptimize(t *testing.T) {
	a := serverDef{Command: "x"}
	for _, b := range []serverDef{
		{Command: "x", Optimize: allObserve, SpillBytes: defaultSpillBytes},
		{Command: "x", Optimize: allObserve},
		{Command: "x", SpillBytes: defaultSpillBytes},
		{Command: "x", Optimize: optimizeDef{Compact: "on", Spill: "off"}, SpillBytes: 50000},
	} {
		if !sameChild(a, b) {
			t.Errorf("%+v: another child", b)
		}
		s := newServer("t", a, io.Discard)
		if s.setDef(b) || s.def.Optimize != b.Optimize || s.def.SpillBytes != b.SpillBytes {
			t.Errorf("setDef(%+v): restart, or not kept", b)
		}
	}
}

// The dashboard's PUT validates optimize and spillBytes, writes them, removes them when absent, and never restarts
// the child for them: not for a change, not for the defaults written out.
func TestOptimizePut(t *testing.T) {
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
	def := got.Servers["fake"]
	if strings.Contains(body, "optimize") || strings.Contains(body, "spillBytes") {
		t.Errorf("GET without optimize: %s", body)
	}
	put := func(body string) (int, string) {
		t.Helper()
		resp, b := do(t, base, call{method: "PUT", path: "/admin/config/servers/fake", body: body, hdr: xrb})
		return resp.StatusCode, b
	}
	fake := func() map[string]any {
		return readJSONFile(t, cfg)["mcpServers"].(map[string]any)["fake"].(map[string]any)
	}
	with := func(o optimizeDef, spill int) string {
		d := def
		d.Optimize, d.SpillBytes = o, spill
		return string(mustJSON(d))
	}
	for _, c := range []struct{ body, want string }{
		{with(optimizeDef{Compact: "yes"}, 0), "optimize.compact"},
		{with(optimizeDef{}, 10), "spillBytes"},
		{strings.Replace(with(optimizeDef{Compact: "on"}, 0), `"compact"`, `"compactt"`, 1), `"compactt", which is not a rule`},
	} {
		if code, b := put(c.body); code != 400 || !strings.Contains(b, c.want) {
			t.Errorf("PUT %s: %d %s", c.body, code, b)
		}
	}
	if _, ok := fake()["optimize"]; ok {
		t.Error("a refused PUT wrote optimize")
	}
	for _, c := range []struct {
		o     optimizeDef
		spill int
	}{{optimizeDef{Compact: "on", DropEmpty: "off"}, 30000}, {allObserve, defaultSpillBytes}, {optimizeDef{}, 0}} {
		if code, b := put(with(c.o, c.spill)); code != 200 {
			t.Fatalf("PUT %+v: %d %s", c, code, b)
		}
		f := fake()
		_, hasOpt := f["optimize"]
		if c.o == (optimizeDef{}) && (hasOpt || f["spillBytes"] != nil) || c.o != (optimizeDef{}) && (!hasOpt || f["spillBytes"] != float64(c.spill)) {
			t.Errorf("PUT %+v: file %v", c, f)
		}
		if s.def.Optimize != c.o || s.def.SpillBytes != c.spill {
			t.Errorf("PUT %+v: applied %+v %d", c, s.def.Optimize, s.def.SpillBytes)
		}
		if st := s.status(); st.Pid != pid || st.Restarts != restarts {
			t.Errorf("PUT %+v restarted the child: pid %d -> %+v", c, pid, st)
		}
	}
}

// The gains of a period, by rule and by tool, observed apart from applied, from the day files (they survive a
// restart), for a client or all.
func TestGains(t *testing.T) {
	dir := t.TempDir()
	call := func(when, client, server, name string, opt ...optCount) callRecord {
		return callRecord{Time: localTime(t, when), Client: client, Server: server, Method: "tools/call", Name: name, Status: "ok", Bytes: 10, Opt: opt}
	}
	writeDay(t, dir, "2026-05-30", call("2026-05-30 10:00", "cc", "db", "q", optCount{"compact", false, 10, 5}))
	writeDay(t, dir, "2026-06-05",
		call("2026-06-05 10:00", "cc", "db", "q", optCount{"compact", false, 100, 60}, optCount{"dropEmpty", false, 100, 90}),
		call("2026-06-05 11:00", "cc", "db", "plain"),
		call("2026-06-05 12:00", "cx", "db", "q", optCount{"compact", true, 50, 30}))
	writeDay(t, dir, "2026-06-07", call("2026-06-07 10:00", "cc", "fs", "tree", optCount{"compact", false, 1000, 500}))
	now := localTime(t, "2026-06-10 12:00")
	w, err := newWindow("7d", now)
	if err != nil {
		t.Fatal(err)
	}
	c := &statsCache{}
	days, _ := c.days(dir, now, w.oldest(), w.last)
	row := func(g ruleGains) string {
		return fmt.Sprintf("%s %d %d-%d %d %d-%d", g.Rule, g.Observed.Calls, g.Observed.Before, g.Observed.After, g.Applied.Calls, g.Applied.Before, g.Applied.After)
	}
	check := func(client string, rules, tools []string) {
		t.Helper()
		g := gainsOf(days, w.from, w.to, client)
		var gotRules, gotTools []string
		for _, r := range g.Rules {
			gotRules = append(gotRules, row(*r))
		}
		for _, r := range g.Tools {
			gotTools = append(gotTools, r.Server+" "+r.Name+" "+row(r.ruleGains))
		}
		if !slices.Equal(gotRules, rules) || !slices.Equal(gotTools, tools) {
			t.Errorf("client %q:\nrules %q\ntools %q", client, gotRules, gotTools)
		}
	}
	check("", []string{"compact 2 1100-560 1 50-30", "dropEmpty 1 100-90 0 0-0", "spill 0 0-0 0 0-0"},
		[]string{"fs tree compact 1 1000-500 0 0-0", "db q compact 1 100-60 1 50-30", "db q dropEmpty 1 100-90 0 0-0"})
	check("cx", []string{"compact 0 0-0 1 50-30", "dropEmpty 0 0-0 0 0-0", "spill 0 0-0 0 0-0"}, []string{"db q compact 0 0-0 1 50-30"})
	if g := gainsOf(days, w.prev, w.from, ""); row(*g.Rules[0]) != "compact 1 10-5 0 0-0" {
		t.Errorf("previous period: %s", row(*g.Rules[0]))
	}
}

// GET /admin/analysis/gains: the parameters of /admin/analysis, every rule even at zero, previous only when the day
// files reach back to its start and it has gains.
func TestGainsEndpoint(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	day := func(d int) string { return now.AddDate(0, 0, d).Format(time.DateOnly) }
	opt := []optCount{{"compact", false, 100, 40}}
	writeDay(t, dir, day(0), callRecord{Time: now.Add(-time.Minute), Client: "cc", Server: "db", Method: "tools/call", Name: "q", Status: "ok", Opt: opt})
	writeDay(t, dir, day(-8), callRecord{Time: now.AddDate(0, 0, -8), Client: "cc", Server: "db", Method: "tools/call", Name: "q", Status: "ok", Opt: opt})
	ts := httptest.NewServer(newMux(&registry{logDir: dir}, newGuard(defaultAddr, nil, "")))
	t.Cleanup(ts.Close)
	get := func(path string) (int, *gainsReport) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var g gainsReport
		json.NewDecoder(resp.Body).Decode(&g)
		return resp.StatusCode, &g
	}
	for _, p := range []string{"", "?period=1y", "?period=7d&from=2026-01-01&to=2026-01-02", "?from=2026-01-01"} {
		if code, _ := get("/admin/analysis/gains" + p); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", p, code)
		}
	}
	code, g := get("/admin/analysis/gains?period=7d")
	if code != http.StatusOK || len(g.Rules) != 3 || g.Rules[0].Observed != (gainCount{1, 100, 40}) || g.Rules[2].Rule != "spill" || len(g.Tools) != 1 {
		t.Fatalf("7d: %d %+v", code, g)
	}
	if g.Previous != nil {
		t.Error("previous while the day files start inside it")
	}
	writeDay(t, dir, day(-14))
	if _, g = get("/admin/analysis/gains?period=7d"); g.Previous == nil || g.Previous.Rules[0].Observed != (gainCount{1, 100, 40}) || g.Previous.Previous != nil {
		t.Errorf("previous: %+v", g.Previous)
	}
	if _, g = get("/admin/analysis/gains?period=24h&client=other"); g.Rules[0].Observed.Calls != 0 || len(g.Tools) != 0 || g.Tools == nil {
		t.Errorf("another client: %+v", g)
	}
	if code, g = get(fmt.Sprintf("/admin/analysis/gains?from=%s&to=%s", day(-1), day(0))); code != 200 || g.Rules[0].Observed.Calls != 1 {
		t.Errorf("range: %d %+v", code, g)
	}
	resp, err := http.Get(ts.URL + "/admin/analysis/gains?period=24h")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw map[string]any
	json.NewDecoder(resp.Body).Decode(&raw)
	rules, _ := raw["rules"].([]any)
	tools, _ := raw["tools"].([]any)
	if len(rules) != 3 || len(tools) != 1 {
		t.Fatalf("JSON: %v", raw)
	}
	for _, k := range []string{"server", "name", "rule", "observed", "applied"} {
		if _, ok := tools[0].(map[string]any)[k]; !ok {
			t.Errorf("tool row without %s: %v", k, tools[0])
		}
	}
	if o, _ := rules[0].(map[string]any)["applied"].(map[string]any); o == nil || o["calls"] == nil || o["before"] == nil || o["after"] == nil {
		t.Errorf("rule row: %v", rules[0])
	}
}
