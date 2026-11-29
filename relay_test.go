package main

import (
	"bufio"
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
	"sync"
	"testing"
	"time"
)

// The test binary also serves as a fake stdio MCP server (RELAY_FAKE_CHILD=1).
func TestMain(m *testing.M) {
	if os.Getenv("RELAY_FAKE_CHILD") == "1" {
		fakeChild()
		return
	}
	os.Exit(m.Run())
}

func fakeChild() {
	in := bufio.NewReader(os.Stdin)
	var mu sync.Mutex
	out := json.NewEncoder(os.Stdout)
	send := func(v any) { mu.Lock(); out.Encode(v); mu.Unlock() }
	inits, cancelled, sawRoots, initVersion := 0, 0, false, ""
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var m struct {
			ID     json.RawMessage            `json:"id"`
			Method string                     `json:"method"`
			Params map[string]json.RawMessage `json:"params"`
		}
		json.Unmarshal(line, &m)
		reply := func(id json.RawMessage, result any) {
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		}
		switch m.Method {
		case "initialize":
			inits++
			var caps map[string]any
			json.Unmarshal(m.Params["capabilities"], &caps)
			_, sawRoots = caps["roots"]
			json.Unmarshal(m.Params["protocolVersion"], &initVersion)
			reply(m.ID, map[string]any{"protocolVersion": "2025-06-18",
				"capabilities": map[string]any{"tools": map[string]any{"listChanged": true}, "extensions": map[string]any{"io.modelcontextprotocol/skills": map[string]any{}}},
				"serverInfo":   map[string]any{"name": "fake", "version": "1"}})
		case "state":
			reply(m.ID, map[string]any{"inits": inits, "sawRoots": sawRoots, "cancelled": cancelled, "pid": os.Getpid(), "initVersion": initVersion})
		case "skills/list":
			reply(m.ID, map[string]any{"skills": []any{map[string]any{"name": "demo"}}})
		case "echo": // waits params.ms, sends progress if a token is provided, returns params.value
			go func(id json.RawMessage, p map[string]json.RawMessage) {
				var meta map[string]json.RawMessage
				json.Unmarshal(p["_meta"], &meta)
				if tok := meta["progressToken"]; tok != nil {
					send(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{"progressToken": tok, "progress": 1}})
				}
				var ms int
				json.Unmarshal(p["ms"], &ms)
				time.Sleep(time.Duration(ms) * time.Millisecond)
				reply(id, map[string]any{"value": p["value"], "meta": p["_meta"]})
			}(m.ID, m.Params)
		case "tools/list":
			reply(m.ID, map[string]any{"tools": []any{map[string]any{"name": "sleep", "description": "Waits N seconds then replies",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"seconds": map[string]any{"type": "number"}}, "required": []string{"seconds"}}}}})
		case "tools/call":
			go func(id json.RawMessage, p map[string]json.RawMessage) {
				var a struct {
					Arguments struct{ Seconds float64 } `json:"arguments"`
				}
				json.Unmarshal(mustJSON(p), &a)
				time.Sleep(time.Duration(a.Arguments.Seconds * float64(time.Second)))
				reply(id, map[string]any{"content": []any{map[string]any{"type": "text", "text": "finished after " + string(p["arguments"])}}})
			}(m.ID, m.Params)
		case "notify": // legacy notifications a listen stream must filter, the one it asked for last
			for _, n := range []string{"notifications/message", "notifications/prompts/list_changed", "notifications/tools/list_changed"} {
				send(map[string]any{"jsonrpc": "2.0", "method": n})
			}
			reply(m.ID, map[string]any{})
		case "crash":
			os.Exit(3)
		case "notifications/cancelled":
			cancelled++
		case "notifications/initialized":
		default:
			if m.ID != nil {
				send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "inconnu"}})
			}
		}
	}
}

func newTestRelay(t *testing.T) string {
	_, base := newTestServer(t)
	return base
}

func newTestServer(t *testing.T) (*server, string) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := newServer("fake", serverDef{Command: exe, Env: map[string]string{"RELAY_FAKE_CHILD": "1"}}, io.Discard)
	go s.supervise()
	reg := &registry{servers: map[string]*server{"fake": s}, logDir: t.TempDir(), started: time.Now()}
	ts := httptest.NewServer(newMux(reg, newGuard(defaultAddr, nil, "")))
	t.Cleanup(func() { ts.Close(); s.stop() })
	return s, ts.URL
}

type rpcMsg map[string]json.RawMessage

func newPost(ctx context.Context, base, body string) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, "POST", base+"/servers/fake/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	return req
}

func post(t *testing.T, base, sess, body string) ([]rpcMsg, string) {
	t.Helper()
	req := newPost(context.Background(), base, body)
	if sess != "" {
		req.Header.Set("Mcp-Session-Id", sess)
	}
	msgs, resp := send(t, req)
	if resp == nil {
		return nil, ""
	}
	return msgs, resp.Header.Get("Mcp-Session-Id")
}

// send returns the JSON-RPC messages of the reply (single JSON or SSE) and the response, body consumed.
func send(t *testing.T, req *http.Request) ([]rpcMsg, *http.Response) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return nil, nil
	}
	defer resp.Body.Close()
	var out []rpcMsg
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m rpcMsg
				json.Unmarshal([]byte(d), &m)
				out = append(out, m)
			}
		}
	} else if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		var m rpcMsg
		json.NewDecoder(resp.Body).Decode(&m)
		out = append(out, m)
	}
	return out, resp
}

const initBody = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18",
	"capabilities":{"roots":{"listChanged":true},"extensions":{"io.modelcontextprotocol/skills":{}}},"clientInfo":{"name":"test","version":"1"}}}`

func newSession(t *testing.T, base string) string {
	t.Helper()
	msgs, sess := post(t, base, "", initBody)
	if sess == "" || len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "io.modelcontextprotocol/skills") {
		t.Fatalf("initialize: session %q, reply %v", sess, msgs)
	}
	return sess
}

func childState(t *testing.T, base, sess string) (st struct {
	Inits, Cancelled, Pid int
	SawRoots              bool
	InitVersion           string
}) {
	t.Helper()
	msgs, _ := post(t, base, sess, `{"jsonrpc":"2.0","id":"st","method":"state"}`)
	if len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &st) != nil {
		t.Fatalf("state: %v", msgs)
	}
	return st
}

func TestSharedChild(t *testing.T) {
	base := newTestRelay(t)
	a, b := newSession(t, base), newSession(t, base)
	if a == b {
		t.Fatal("two sessions with the same id")
	}
	if st := childState(t, base, a); st.Inits != 1 || st.SawRoots {
		t.Fatalf("the child must be initialized once, without roots: %+v", st)
	}

	// Same id 1 in two sessions at once: each gets its own reply.
	var wg sync.WaitGroup
	for sess, v := range map[string]string{a: "A", b: "B"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms := map[string]string{"A": "300", "B": "50"}[v]
			msgs, _ := post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"echo","params":{"value":"`+v+`","ms":`+ms+`}}`)
			if len(msgs) != 1 || string(msgs[0]["id"]) != "1" || !strings.Contains(string(msgs[0]["result"]), `"`+v+`"`) {
				t.Errorf("session %s: %v", v, msgs)
			}
		}()
	}
	wg.Wait()

	// Method unknown to the relay: forwarded as is.
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":2,"method":"skills/list"}`); len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "demo") {
		t.Fatalf("skills/list: %v", msgs)
	}

	// Progress token returned to the client in its original form.
	msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":3,"method":"echo","params":{"_meta":{"progressToken":"tok"},"value":"p"}}`)
	if len(msgs) != 2 || !strings.Contains(string(msgs[0]["params"]), `"progressToken":"tok"`) || string(msgs[1]["id"]) != "3" {
		t.Fatalf("progress: %v", msgs)
	}

	// Cancelling A's request 4 does not affect B's request 4.
	done := make(chan []rpcMsg)
	go func() {
		m, _ := post(t, base, a, `{"jsonrpc":"2.0","id":4,"method":"echo","params":{"value":"long","ms":1500}}`)
		done <- m
	}()
	time.Sleep(200 * time.Millisecond)
	post(t, base, a, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":4}}`)
	if msgs, _ := post(t, base, b, `{"jsonrpc":"2.0","id":4,"method":"echo","params":{"value":"court"}}`); len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "court") {
		t.Fatalf("B's request 4: %v", msgs)
	}
	if st := childState(t, base, b); st.Cancelled != 1 {
		t.Fatalf("one cancellation expected on the child side: %+v", st)
	}
	<-done
}

func TestCrashRestart(t *testing.T) {
	base := newTestRelay(t)
	a := newSession(t, base)

	// The session's GET stream, to receive list_changed after the restart.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	events := make(chan string, 8)
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/servers/fake/mcp", nil)
	req.Header.Set("Mcp-Session-Id", a)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET: %v %v", err, resp)
	}
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				events <- d
			}
		}
	}()

	pid1 := childState(t, base, a).Pid
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":5,"method":"crash"}`); len(msgs) != 1 || msgs[0]["error"] == nil {
		t.Fatalf("crash: error expected, got %v", msgs)
	}
	// Same session, no new initialize: the request waits for the new child.
	if st := childState(t, base, a); st.Pid == pid1 || st.Inits != 1 {
		t.Fatalf("new child expected to be initialized once: pid %d -> %+v", pid1, st)
	}
	select {
	case e := <-events:
		if !strings.Contains(e, "notifications/tools/list_changed") {
			t.Fatalf("unexpected event: %s", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("list_changed not received after the restart")
	}
}

func TestAdminStopStart(t *testing.T) {
	base := newTestRelay(t)
	a := newSession(t, base)
	admin := func(action string) *http.Request {
		req, _ := http.NewRequest("POST", base+"/admin/servers/fake/"+action, nil)
		req.Header.Set("X-Ringbearer", "1")
		return req
	}
	http.DefaultClient.Do(admin("stop"))
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":6,"method":"state"}`); len(msgs) != 1 || !strings.Contains(string(msgs[0]["error"]), "maintenance") {
		t.Fatalf("server stopped: error expected, got %v", msgs)
	}
	http.DefaultClient.Do(admin("start"))
	if st := childState(t, base, a); st.Inits != 1 {
		t.Fatalf("after start: %+v", st)
	}
	// Any origin other than localhost is refused.
	req := admin("stop")
	req.Header.Set("Origin", "https://exemple.com")
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("external origin: %d", resp.StatusCode)
	}
}

func waitPid(t *testing.T, s *server, not int) int {
	t.Helper()
	for i := 0; i < 100; i++ {
		if pid := s.status().Pid; pid != 0 && pid != not {
			return pid
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s : pas de nouveau processus", s.name)
	return 0
}

func TestReload(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "relay.json")
	exe, _ := os.Executable()
	def := func(tag string) string {
		return fmt.Sprintf(`{"command":%q,"env":{"RELAY_FAKE_CHILD":"1","TAG":%q}}`, exe, tag)
	}
	write := func(s string) {
		if err := os.WriteFile(cfg, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"mcpServers":{"a":` + def("1") + `,"b":` + def("1") + `}}`)
	// Logs outside t.TempDir: Windows refuses to delete a file still open by the relay.
	logDir, _ := os.MkdirTemp("", "relay-test-logs")
	reg := &registry{cfgPath: cfg, logDir: logDir, servers: map[string]*server{}}
	if err := reg.reload(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, s := range reg.list() {
			s.stop()
		}
	})
	pidA, pidB := waitPid(t, reg.get("a"), 0), waitPid(t, reg.get("b"), 0)

	// a modified, b unchanged, c added: only a is restarted.
	write(`{"mcpServers":{"a":` + def("2") + `,"b":` + def("1") + `,"c":` + def("1") + `}}`)
	if err := reg.reload(); err != nil {
		t.Fatal(err)
	}
	waitPid(t, reg.get("a"), pidA)
	waitPid(t, reg.get("c"), 0)
	if pid := reg.get("b").status().Pid; pid != pidB {
		t.Fatalf("b must not restart: %d -> %d", pidB, pid)
	}

	// Unreadable file (save in progress): nothing changes.
	write(`{"mcpServers":{"a":`)
	if reg.reload() == nil || len(reg.list()) != 3 {
		t.Fatalf("invalid config accepted: %d servers", len(reg.list()))
	}

	// c removed or disabled: it disappears.
	write(`{"mcpServers":{"a":` + def("2") + `,"b":` + def("1") + `,"c":{"command":"x","enabled":false}}}`)
	if err := reg.reload(); err != nil || reg.get("c") != nil || len(reg.list()) != 2 {
		t.Fatalf("c should have been removed: %v %d", err, len(reg.list()))
	}
}

func TestBuildCmdEnv(t *testing.T) {
	t.Setenv("RELAY_TEST_SECRET", "s3cr3t")
	cmd, err := buildCmd(serverDef{Command: "node", Args: []string{"--k=${RELAY_TEST_SECRET}"}, Env: map[string]string{"K": "a${RELAY_TEST_SECRET}b"}})
	if err != nil || cmd.Args[1] != "--k=s3cr3t" || !slices.Contains(cmd.Env, "K=as3cr3tb") {
		t.Fatalf("substitution: %v %v", err, cmd)
	}
	if _, err := buildCmd(serverDef{Command: "node", Env: map[string]string{"K": "${RELAY_TEST_ABSENTE}"}}); err == nil || !strings.Contains(err.Error(), "RELAY_TEST_ABSENTE") {
		t.Fatalf("missing variable: error expected, got %v", err)
	}
}

// ---- Protocol revision 2026-07-28: sessionless clients, translated up to the legacy child ----

const modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"modern","version":"1"},` +
	`"io.modelcontextprotocol/clientCapabilities":{"roots":{"listChanged":true},"extensions":{"io.modelcontextprotocol/skills":{}}}}`

func modernBody(id, method, params string) string {
	if params != "" {
		params += ","
	}
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"` + method + `","params":{` + params + modernMeta + `}}`
}

func newModernPost(ctx context.Context, base, body string) *http.Request {
	req := newPost(ctx, base, body)
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	return req
}

func TestModernDiscover(t *testing.T) {
	base := newTestRelay(t) // fresh relay: discover is also the first client
	msgs, resp := send(t, newModernPost(context.Background(), base, modernBody(`"d1"`, "server/discover", "")))
	if resp == nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Mcp-Session-Id") != "" || len(msgs) != 1 {
		t.Fatalf("discover: %v %v", resp, msgs)
	}
	var r struct {
		ResultType        string
		SupportedVersions []string
		Capabilities      struct{ Extensions map[string]json.RawMessage }
		Meta              map[string]struct{ Name string } `json:"_meta"`
		TtlMs             *int
		CacheScope        string
	}
	json.Unmarshal(msgs[0]["result"], &r)
	if string(msgs[0]["id"]) != `"d1"` || r.ResultType != "complete" || !slices.Equal(r.SupportedVersions, []string{"2026-07-28"}) ||
		r.Capabilities.Extensions["io.modelcontextprotocol/skills"] == nil || r.Meta["io.modelcontextprotocol/serverInfo"].Name != "fake" ||
		r.TtlMs == nil || r.CacheScope == "" {
		t.Fatalf("discover result: %s", msgs[0]["result"])
	}
}

func TestModernFirstClient(t *testing.T) {
	base := newTestRelay(t)
	msgs, _ := send(t, newModernPost(context.Background(), base, modernBody("1", "tools/list", "")))
	if len(msgs) != 1 {
		t.Fatalf("tools/list: %v", msgs)
	}
	for _, want := range []string{`"sleep"`, `"resultType":"complete"`, `"ttlMs":0`, `"cacheScope":"private"`} {
		if !strings.Contains(string(msgs[0]["result"]), want) {
			t.Fatalf("tools/list without %s: %s", want, msgs[0]["result"])
		}
	}
	// A legacy client afterwards shares the child initialized from the modern _meta (roots stripped).
	if st := childState(t, base, newSession(t, base)); st.Inits != 1 || st.SawRoots || st.InitVersion != "2025-11-25" {
		t.Fatalf("one 2025-11-25 initialize without roots expected: %+v", st)
	}
}

// clientCapabilities that is not an object must not skip the version pin of the child's initialize.
func TestModernFirstClientBadCapabilities(t *testing.T) {
	base := newTestRelay(t)
	body := strings.Replace(modernBody("1", "tools/list", ""), `"io.modelcontextprotocol/clientCapabilities":{"roots":{"listChanged":true},"extensions":{"io.modelcontextprotocol/skills":{}}}`,
		`"io.modelcontextprotocol/clientCapabilities":"x"`, 1)
	if msgs, _ := send(t, newModernPost(context.Background(), base, body)); len(msgs) != 1 || msgs[0]["result"] == nil {
		t.Fatalf("tools/list: %v", msgs)
	}
	if st := childState(t, base, newSession(t, base)); st.Inits != 1 || st.InitVersion != "2025-11-25" {
		t.Fatalf("one 2025-11-25 initialize expected: %+v", st)
	}
}

// Progress token kept for the client; the child sees only the (relay's) progressToken in _meta.
func TestModernProgress(t *testing.T) {
	base := newTestRelay(t)
	body := `{"jsonrpc":"2.0","id":3,"method":"echo","params":{"value":"p",` + strings.Replace(modernMeta, `"_meta":{`, `"_meta":{"progressToken":"tok",`, 1) + `}}`
	msgs, _ := send(t, newModernPost(context.Background(), base, body))
	if len(msgs) != 2 || !strings.Contains(string(msgs[0]["params"]), `"progressToken":"tok"`) || string(msgs[1]["id"]) != "3" {
		t.Fatalf("progress: %v", msgs)
	}
	var r struct {
		ResultType string
		Meta       map[string]json.RawMessage
	}
	json.Unmarshal(msgs[1]["result"], &r)
	if r.ResultType != "complete" || len(r.Meta) != 1 || r.Meta["progressToken"] == nil {
		t.Fatalf("result: %s", msgs[1]["result"])
	}
}

func TestModernMixedEras(t *testing.T) {
	base := newTestRelay(t)
	a := newSession(t, base)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // legacy, id 1: reply identical to today (no 2026-07-28 fields)
		defer wg.Done()
		msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"echo","params":{"value":"L","ms":300}}`)
		if len(msgs) != 1 || string(msgs[0]["id"]) != "1" || !strings.Contains(string(msgs[0]["result"]), `"L"`) || strings.Contains(string(msgs[0]["result"]), "resultType") {
			t.Errorf("legacy: %v", msgs)
		}
	}()
	go func() { // modern, same id 1, with a stale session header that must be ignored
		defer wg.Done()
		req := newModernPost(context.Background(), base, modernBody("1", "echo", `"value":"M","ms":50`))
		req.Header.Set("Mcp-Session-Id", "stale")
		msgs, _ := send(t, req)
		res := ""
		if len(msgs) == 1 {
			res = string(msgs[0]["result"])
		}
		// The child got a legacy-shaped request (no 2026-07-28 _meta keys); echo is not cacheable.
		if res == "" || string(msgs[0]["id"]) != "1" || !strings.Contains(res, `"M"`) || !strings.Contains(res, `"resultType":"complete"`) ||
			strings.Contains(res, "io.modelcontextprotocol/") || strings.Contains(res, "ttlMs") {
			t.Errorf("modern: %v", msgs)
		}
	}()
	wg.Wait()

	msgs, _ := send(t, newModernPost(context.Background(), base, modernBody("2", "skills/list", "")))
	if len(msgs) != 1 {
		t.Fatalf("skills/list: %v", msgs)
	}
	for _, want := range []string{`"demo"`, `"resultType":"complete"`, `"ttlMs":0`, `"cacheScope":"private"`} {
		if !strings.Contains(string(msgs[0]["result"]), want) {
			t.Fatalf("skills/list without %s: %s", want, msgs[0]["result"])
		}
	}
}

func TestModernUnsupportedVersion(t *testing.T) {
	base := newTestRelay(t)
	body := strings.Replace(modernBody("7", "tools/list", ""), "2026-07-28", "2099-01-01", 1)
	msgs, resp := send(t, newPost(context.Background(), base, body))
	var e struct {
		Code int
		Data struct {
			Supported []string
			Requested string
		}
	}
	if resp == nil || resp.StatusCode != http.StatusBadRequest || len(msgs) != 1 || string(msgs[0]["id"]) != "7" ||
		json.Unmarshal(msgs[0]["error"], &e) != nil || e.Code != -32022 || !slices.Contains(e.Data.Supported, "2026-07-28") || e.Data.Requested != "2099-01-01" {
		t.Fatalf("unsupported version: %v %v", resp, msgs)
	}

	// A refused notification: the error carries no id.
	body = strings.Replace(strings.Replace(body, `"id":7,`, "", 1), `"method":"tools/list"`, `"method":"notifications/x"`, 1)
	if msgs, resp := send(t, newPost(context.Background(), base, body)); resp == nil || resp.StatusCode != http.StatusBadRequest || len(msgs) != 1 ||
		msgs[0]["id"] != nil || !strings.Contains(string(msgs[0]["error"]), "-32022") {
		t.Fatalf("unsupported version, notification: %v %v", resp, msgs)
	}

	// Another version in _meta: a legacy SDK may put its own there. Served within a valid session, -32022 without.
	legacy := `{"jsonrpc":"2.0","id":8,"method":"echo","params":{"value":"v","_meta":{"io.modelcontextprotocol/protocolVersion":"2025-11-25"}}}`
	if msgs, _ := post(t, base, newSession(t, base), legacy); len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), `"v"`) {
		t.Fatalf("legacy session with a version in _meta: %v", msgs)
	}
	if msgs, resp := send(t, newPost(context.Background(), base, legacy)); resp == nil || resp.StatusCode != http.StatusBadRequest ||
		len(msgs) != 1 || !strings.Contains(string(msgs[0]["error"]), "-32022") {
		t.Fatalf("legacy version in _meta without session: %v %v", resp, msgs)
	}
}

func TestModernCancelOnDisconnect(t *testing.T) {
	s, base := newTestServer(t)
	a := newSession(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(newModernPost(ctx, base, modernBody("9", "echo", `"value":"x","ms":5000`))); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	for i := 0; s.status().InFlight != 1; i++ { // the echo has reached the child
		if i == 100 {
			t.Fatal("modern echo never forwarded")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	for i := 0; childState(t, base, a).Cancelled != 1; i++ {
		if i == 50 {
			t.Fatal("dropped connection: no notifications/cancelled on the child side")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Removed at once, not when the child (which may never reply) answers.
	if n := s.status().InFlight; n != 0 {
		t.Fatalf("%d request(s) still pending after the cancellation", n)
	}
}

func TestModernListen(t *testing.T) {
	s, base := newTestServer(t)
	a := newSession(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	resp, err := http.DefaultClient.Do(newModernPost(ctx, base, modernBody(`"sub-1"`, "subscriptions/listen",
		`"notifications":{"toolsListChanged":true,"promptsListChanged":false,"resourceSubscriptions":["file:///x"]}`)))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("listen: %v %v", err, resp)
	}
	events := make(chan rpcMsg, 8)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m rpcMsg
				json.Unmarshal([]byte(d), &m)
				events <- m
			}
		}
	}()
	next := func() rpcMsg {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(5 * time.Second):
			t.Fatal("no event on the listen stream")
			return nil
		}
	}
	// Only what the relay honors is acknowledged; the subscription id is the raw listen request id.
	if ack := next(); str(ack["method"]) != "notifications/subscriptions/acknowledged" ||
		string(ack["params"]) != `{"_meta":{"io.modelcontextprotocol/subscriptionId":"sub-1"},"notifications":{"toolsListChanged":true}}` {
		t.Fatalf("first event must be the acknowledgement: %v", ack)
	}
	if n := s.status().Sessions; n != 2 { // legacy session + listen stream, for the dashboard
		t.Fatalf("sessions: %d", n)
	}
	// The child's own notifications: only the requested type reaches the stream.
	post(t, base, a, `{"jsonrpc":"2.0","id":4,"method":"notify"}`)
	if e := next(); str(e["method"]) != "notifications/tools/list_changed" || string(e["params"]) != `{"_meta":{"io.modelcontextprotocol/subscriptionId":"sub-1"}}` {
		t.Fatalf("only tools/list_changed expected: %v", e)
	}
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":5,"method":"crash"}`); len(msgs) != 1 || msgs[0]["error"] == nil {
		t.Fatalf("crash: error expected, got %v", msgs)
	}
	if e := next(); str(e["method"]) != "notifications/tools/list_changed" || string(e["params"]) != `{"_meta":{"io.modelcontextprotocol/subscriptionId":"sub-1"}}` {
		t.Fatalf("list_changed after the restart expected: %v", e)
	}
}

// Regression guard: this 404 is what makes legacy clients re-initialize. A plain _meta (progressToken)
// must not be taken for a 2026-07-28 request.
func TestLegacyUnknownSession404(t *testing.T) {
	base := newTestRelay(t)
	for _, sess := range []string{"", "unknown"} {
		req := newPost(context.Background(), base, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"progressToken":1}}}`)
		if sess != "" {
			req.Header.Set("Mcp-Session-Id", sess)
		}
		if _, resp := send(t, req); resp == nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("session %q: 404 expected, got %v", sess, resp)
		}
	}
}
