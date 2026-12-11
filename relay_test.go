package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary also serves as a fake stdio MCP server (RELAY_FAKE_CHILD=1), and as ringbearer itself
// (RINGBEARER_TEST_MAIN=1, version from RINGBEARER_TEST_VERSION) for the update tests.
func TestMain(m *testing.M) {
	if os.Getenv("RELAY_FAKE_CHILD") == "1" {
		fakeChild()
		return
	}
	switch os.Getenv("RINGBEARER_TEST_EXIT") { // how a relay can end, for TestRelayCrashed
	case "panic":
		panic("test crash")
	case "fatal":
		relayFatal("test fatal")
	case "sleep":
		time.Sleep(time.Minute)
		return
	}
	if os.Getenv("RINGBEARER_TEST_MAIN") == "1" {
		if v := os.Getenv("RINGBEARER_TEST_VERSION"); v != "" {
			version = v
		}
		main()
		return
	}
	os.Exit(m.Run())
}

func fakeChild() {
	in := bufio.NewReader(os.Stdin)
	var mu sync.Mutex
	out := json.NewEncoder(os.Stdout)
	send := func(v any) { mu.Lock(); out.Encode(v); mu.Unlock() }
	inits, cancelled, pings, sawRoots, initVersion := 0, 0, 0, false, ""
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
			if os.Getenv("RELAY_FAKE_REJECT_INIT") == "1" {
				send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32602, "message": "rejected"}})
				continue
			}
			// A buggy server: "result": null to its first initialize; the marker file makes the restarted child sane.
			if marker := os.Getenv("RELAY_FAKE_INIT_NULL"); marker != "" {
				if f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
					f.Close()
					reply(m.ID, nil)
					continue
				}
			}
			inits++
			var caps map[string]any
			json.Unmarshal(m.Params["capabilities"], &caps)
			_, sawRoots = caps["roots"]
			json.Unmarshal(m.Params["protocolVersion"], &initVersion)
			res := map[string]any{"protocolVersion": "2025-06-18",
				"capabilities": map[string]any{"tools": map[string]any{"listChanged": true}, "extensions": map[string]any{"io.modelcontextprotocol/skills": map[string]any{}}},
				"serverInfo":   map[string]any{"name": cmp.Or(os.Getenv("RELAY_FAKE_NAME"), "fake"), "version": "1"}}
			if v := os.Getenv("RELAY_FAKE_INSTRUCTIONS"); v != "" {
				res["instructions"] = v
			}
			reply(m.ID, res)
		case "state":
			reply(m.ID, map[string]any{"inits": inits, "sawRoots": sawRoots, "cancelled": cancelled, "pings": pings, "pid": os.Getpid(), "initVersion": initVersion})
		case "ping": // the relay's own: it answers the clients' pings itself
			pings++
			reply(m.ID, map[string]any{})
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
			tools := []any{map[string]any{"name": "sleep", "description": "Waits N seconds then replies",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"seconds": map[string]any{"type": "number"}}, "required": []string{"seconds"}}}}
			if os.Getenv("RELAY_FAKE_CRASH_DIR") != "" {
				ro := map[string]any{"readOnlyHint": true}
				tools = append(tools, map[string]any{"name": "look", "annotations": ro}, map[string]any{"name": "lookcrash", "annotations": ro},
					map[string]any{"name": "write", "annotations": map[string]any{"readOnlyHint": false}})
			}
			if os.Getenv("RELAY_FAKE_OWN_INTENT") == "1" { // a tool with its own intent argument, one with no properties
				tools = append(tools, map[string]any{"name": "own", "inputSchema": map[string]any{"type": "object",
					"properties": map[string]any{"intent": map[string]any{"type": "integer"}}}},
					map[string]any{"name": "bare", "inputSchema": map[string]any{"type": "object"}})
			}
			if os.Getenv("RELAY_FAKE_RAW") == "1" {
				tools = append(tools, map[string]any{"name": "raw", "annotations": map[string]any{"readOnlyHint": true}}, map[string]any{"name": "rawrw"})
			}
			reply(m.ID, map[string]any{"tools": tools})
		case "tools/call":
			if dir := os.Getenv("RELAY_FAKE_CRASH_DIR"); dir != "" && crashes(dir, m.Params) {
				os.Exit(3)
			}
			// raw and rawrw (not read-only) return arguments.result as their result.
			var raw struct {
				Name      string
				Arguments struct{ Result json.RawMessage }
			}
			if json.Unmarshal(mustJSON(m.Params), &raw); raw.Name == "raw" || raw.Name == "rawrw" {
				reply(m.ID, raw.Arguments.Result)
				continue
			}
			go func(id json.RawMessage, p map[string]json.RawMessage) {
				var a struct {
					Name      string
					Arguments struct{ Seconds float64 } `json:"arguments"`
				}
				json.Unmarshal(mustJSON(p), &a)
				time.Sleep(time.Duration(a.Arguments.Seconds * float64(time.Second)))
				// "fail": a tool failure, which MCP returns as a result with isError.
				reply(id, map[string]any{"content": []any{map[string]any{"type": "text", "text": "finished after " + string(p["arguments"])}}, "isError": a.Name == "fail"})
			}(m.ID, m.Params)
		case "notify": // legacy notifications a listen stream must filter, the one it asked for last
			for _, n := range []string{"notifications/message", "notifications/prompts/list_changed", "notifications/tools/list_changed"} {
				send(map[string]any{"jsonrpc": "2.0", "method": n})
			}
			reply(m.ID, map[string]any{})
		case "crash":
			os.Exit(3)
		case "hang": // never replies, as a child that honors notifications/cancelled

		// gated stops reading stdin until the RELAY_FAKE_GATE file exists, then pings the relay (unless params.ping
		// is false) and replies 1 MB.
		case "gated":
			for gate := os.Getenv("RELAY_FAKE_GATE"); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(gate); err == nil {
					break
				}
			}
			if string(m.Params["ping"]) != "false" {
				send(map[string]any{"jsonrpc": "2.0", "id": "gated-ping", "method": "ping"})
			}
			reply(m.ID, map[string]any{"pad": strings.Repeat("x", 1<<20)})
		case "": // the relay's reply to gated's ping
		case "notifications/cancelled":
			cancelled++
		case "notifications/initialized":
		default:
			if m.ID != nil {
				send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "unknown method"}})
			}
		}
	}
}

// crashes: with RELAY_FAKE_CRASH_DIR, the tools look and write make the child die at their first call
// (a marker file per tool remembers it across restarts), lookcrash at every call.
func crashes(dir string, params map[string]json.RawMessage) bool {
	var name string
	json.Unmarshal(params["name"], &name)
	switch name {
	case "lookcrash":
		return true
	case "look", "write":
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
		}
		return err == nil
	}
	return false
}

func newTestRelay(t *testing.T) string {
	_, base := newTestServer(t)
	return base
}

func fakeDef(t *testing.T) serverDef {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return serverDef{Command: exe, Env: map[string]string{"RELAY_FAKE_CHILD": "1"}}
}

func newTestServer(t *testing.T) (*server, string) {
	return newTestServerDef(t, fakeDef(t))
}

func newTestServerDef(t *testing.T, def serverDef) (*server, string) {
	s := newServer("fake", def, io.Discard)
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
	Inits, Cancelled, Pings, Pid int
	SawRoots                     bool
	InitVersion                  string
}) {
	t.Helper()
	msgs, _ := post(t, base, sess, `{"jsonrpc":"2.0","id":"st","method":"state"}`)
	if len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &st) != nil {
		t.Fatalf("state: %v", msgs)
	}
	return st
}

func TestSharedChild(t *testing.T) {
	s, base := newTestServer(t)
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
	waitStatus(t, s, "request 4 forwarded", func(st serverStatus) bool { return st.InFlight == 1 })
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
	t.Fatalf("%s: no new process", s.name)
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

	// Invalid idleTimeout on reload: a keeps running its previous definition.
	pidA = reg.get("a").status().Pid
	write(`{"mcpServers":{"a":{"command":"x","idleTimeout":"soon"},"b":` + def("1") + `}}`)
	if err := reg.reload(); err != nil || reg.get("a") == nil || reg.get("a").status().Pid != pidA {
		t.Fatalf("a must keep running: %v", err)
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

// ---- Idle stop, lazy start, admin and counters ----

// waitStatus polls the server's status until ok, or fails after 5 s.
func waitStatus(t *testing.T, s *server, what string, ok func(serverStatus) bool) serverStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := s.status()
		if ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %+v", what, st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func adminPost(base, action string) {
	req, _ := http.NewRequest("POST", base+"/admin/servers/fake/"+action, nil)
	req.Header.Set("X-Ringbearer", "1")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

func isIdle(st serverStatus) bool { return st.State == "idle" && st.Pid == 0 }

func TestIdleStopAndWake(t *testing.T) {
	def := fakeDef(t)
	def.IdleTimeout = "1s"
	s, base := newTestServerDef(t, def)
	if st := s.status(); !isIdle(st) || st.IdleTimeout != "1s" {
		t.Fatalf("lazy: no child before the first request: %+v", st)
	}
	a := newSession(t, base)

	// An open GET stream does not keep the child alive and survives the idle stop.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/servers/fake/mcp", nil)
	req.Header.Set("Mcp-Session-Id", a)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET: %v %v", err, resp)
	}
	events := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				events <- d
			}
		}
	}()

	pid1 := childState(t, base, a).Pid
	if st := waitStatus(t, s, "idle stop", isIdle); st.LastExit != "" {
		t.Fatalf("an idle stop is not an exit to report: %+v", st)
	}
	// A ping is answered by the relay: it does not wake the child.
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":"p","method":"ping"}`); len(msgs) != 1 || msgs[0]["result"] == nil {
		t.Fatalf("ping: %v", msgs)
	}
	if st := s.status(); !isIdle(st) {
		t.Fatalf("woken by a ping: %+v", st)
	}

	// Concurrent requests on the SAME session wake one child, re-initialized once.
	var wg sync.WaitGroup
	pids := make(chan int, 5)
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			msgs, _ := post(t, base, a, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"state"}`, i))
			var st struct{ Pid, Inits int }
			if len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &st) != nil || st.Inits != 1 {
				t.Errorf("request %d after the idle stop: %v", i, msgs)
			}
			pids <- st.Pid
		}()
	}
	wg.Wait()
	close(pids)
	pid2 := <-pids
	for p := range pids {
		if p != pid2 {
			t.Fatalf("two children started: %d and %d", pid2, p)
		}
	}
	if pid2 == pid1 {
		t.Fatalf("same child %d: not stopped", pid1)
	}
	if st := s.status(); st.Restarts != 0 {
		t.Fatalf("an idle stop is not a crash: %+v", st)
	}
	select {
	case e := <-events:
		if !strings.Contains(e, "notifications/tools/list_changed") {
			t.Fatalf("unexpected event: %s", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("list_changed not received after the wake-up")
	}
}

func TestIdleAdminStopStart(t *testing.T) {
	def := fakeDef(t)
	def.IdleTimeout = "1s"
	s, base := newTestServerDef(t, def)
	a := newSession(t, base)
	waitStatus(t, s, "idle stop", isIdle)
	adminPost(base, "stop")
	// Stopped by hand: a request is refused, not a wake-up.
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"state"}`); len(msgs) != 1 || !strings.Contains(string(msgs[0]["error"]), "maintenance") {
		t.Fatalf("stopped: error expected, got %v", msgs)
	}
	if st := s.status(); st.State != "stopped" || st.Pid != 0 {
		t.Fatalf("woken while stopped: %+v", st)
	}
	// Start runs it without a request, then the idle timer stops it again.
	adminPost(base, "start")
	waitStatus(t, s, "start", func(st serverStatus) bool { return st.Pid != 0 })
	waitStatus(t, s, "idle stop after start", isIdle)
}

func TestStartDuringBackoff(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			good := fakeDef(t)
			bad := good
			bad.Env = map[string]string{"RELAY_FAKE_CHILD": "${RELAY_TEST_UNSET}"} // cannot start
			s, base := newTestServerDef(t, bad)
			waitStatus(t, s, "second failure", func(st serverStatus) bool { return st.Restarts >= 2 })
			waitStatus(t, s, "third failure", func(st serverStatus) bool { return st.Restarts >= 3 }) // now in a 4 s backoff
			s.setDef(good)
			t0 := time.Now()
			adminPost(base, action)
			waitStatus(t, s, action, func(st serverStatus) bool { return st.Pid != 0 })
			// Half the backoff: room for a slow process start (Windows runners), none for waiting out the backoff.
			if el := time.Since(t0); el > 2*time.Second {
				t.Fatalf("%s waited for the backoff: %s", action, el)
			}
		})
	}
}

func TestErrorsCountClientRequestsOnly(t *testing.T) {
	def := fakeDef(t)
	def.Env["RELAY_FAKE_REJECT_INIT"] = "1"
	s, _ := newTestServerDef(t, def)
	s.setInitParams(json.RawMessage(`{"capabilities":{}}`), "test")
	if st := waitStatus(t, s, "initialize rejected", func(st serverStatus) bool { return st.Restarts >= 1 }); st.Errors != 0 {
		t.Fatalf("the relay's own initialize counted as a client error: %+v", st)
	}

	s2, base := newTestServer(t)
	post(t, base, newSession(t, base), `{"jsonrpc":"2.0","id":1,"method":"unknown"}`)
	if st := s2.status(); st.Errors != 1 {
		t.Fatalf("a failed client request must count: %+v", st)
	}
}

func TestReadConfigRejects(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "relay.json")
	os.WriteFile(cfg, []byte(`{"mcpServers":{"relay":{"command":"x"},"bad":{"command":"x","idleTimeout":"15 minutes"},
		"neg":{"command":"x","idleTimeout":"-1m"},"tiny":{"command":"x","idleTimeout":"1ns"},"ok":{"command":"x","idleTimeout":"15m"},"off":{"command":"x","idleTimeout":"0"}}}`), 0o644)
	defs, invalid, _, err := readConfig(cfg)
	var names []string
	for n := range defs {
		names = append(names, n)
	}
	slices.Sort(names)
	if err != nil || !slices.Equal(names, []string{"off", "ok"}) || len(invalid) != 4 {
		t.Fatalf("only the valid servers expected: %v %v %v", err, names, invalid)
	}
}

func TestIdleListCache(t *testing.T) {
	def := fakeDef(t)
	def.IdleTimeout = "1s"
	s, base := newTestServerDef(t, def)
	a := newSession(t, base)
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	hasSleep := func(msgs []rpcMsg) bool {
		return len(msgs) == 1 && strings.Contains(string(msgs[0]["result"]), `"sleep"`)
	}
	if msgs, _ := post(t, base, a, list); !hasSleep(msgs) { // goes to the child: fills the cache
		t.Fatalf("tools/list: %v", msgs)
	}
	waitStatus(t, s, "idle stop", isIdle)

	// Asleep: answered from the cache, legacy and modern, without starting a child.
	if msgs, _ := post(t, base, a, list); !hasSleep(msgs) || string(msgs[0]["id"]) != "1" || strings.Contains(string(msgs[0]["result"]), "resultType") {
		t.Fatalf("cached tools/list: %v", msgs)
	}
	if msgs, _ := send(t, newModernPost(context.Background(), base, modernBody("2", "tools/list", ""))); !hasSleep(msgs) || !strings.Contains(string(msgs[0]["result"]), `"ttlMs":0`) {
		t.Fatalf("cached modern tools/list: %v", msgs)
	}
	if st := s.status(); !isIdle(st) {
		t.Fatalf("woken by a cached list: %+v", st)
	}

	// A cursor is not cached: it wakes the child.
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{"cursor":"c"}}`); !hasSleep(msgs) || s.status().Pid == 0 {
		t.Fatalf("tools/list with a cursor must wake the child: %v %+v", msgs, s.status())
	}
	// The child's list_changed drops the cached list: the next one wakes the child.
	post(t, base, a, `{"jsonrpc":"2.0","id":4,"method":"notify"}`)
	waitStatus(t, s, "idle stop", isIdle)
	if msgs, _ := post(t, base, a, list); !hasSleep(msgs) || s.status().Pid == 0 {
		t.Fatalf("tools/list after list_changed must wake the child: %v %+v", msgs, s.status())
	}
}

// New sessions (legacy initialize, modern discover), their tools/list and a modern ping do not wake an idle server.
func TestIdleNewSessionsStayAsleep(t *testing.T) {
	def := fakeDef(t)
	def.IdleTimeout = "1s"
	s, base := newTestServerDef(t, def)
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	post(t, base, newSession(t, base), list) // first start, and fills the list cache
	waitStatus(t, s, "idle stop", isIdle)

	asleep := func(what string, msgs []rpcMsg, want string) {
		t.Helper()
		if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), want) {
			t.Fatalf("%s: %v", what, msgs)
		}
		if st := s.status(); !isIdle(st) {
			t.Fatalf("%s woke the server: %+v", what, st)
		}
	}
	b := newSession(t, base)
	if st := s.status(); !isIdle(st) {
		t.Fatalf("initialize woke the server: %+v", st)
	}
	msgs, _ := post(t, base, b, list)
	asleep("legacy tools/list", msgs, `"sleep"`)
	msgs, _ = send(t, newModernPost(context.Background(), base, modernBody("2", "server/discover", "")))
	asleep("discover", msgs, `"supportedVersions"`)
	msgs, _ = send(t, newModernPost(context.Background(), base, modernBody("3", "tools/list", "")))
	asleep("modern tools/list", msgs, `"sleep"`)
	msgs, _ = send(t, newModernPost(context.Background(), base, modernBody("4", "ping", "")))
	asleep("modern ping", msgs, `"resultType":"complete"`)
}

// The supervisor restarts a relay that crashed or stopped on its own error, never one another program killed.
func TestRelayCrashed(t *testing.T) {
	run := func(mode string, kill bool) error {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "RINGBEARER_TEST_EXIT="+mode)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if kill {
			time.Sleep(200 * time.Millisecond)
			cmd.Process.Kill() // TerminateProcess (code 1) on Windows, SIGKILL on Unix
		}
		return cmd.Wait()
	}
	for _, c := range []struct {
		mode string
		kill bool
		want bool
	}{{"panic", false, true}, {"fatal", false, true}, {"sleep", true, false}} {
		if err := run(c.mode, c.kill); relayCrashed(err) != c.want {
			t.Errorf("%s (killed %v): %s, restart %v, want %v", c.mode, c.kill, exitText(err), !c.want, c.want)
		}
	}
	if relayCrashed(nil) {
		t.Error("exit code 0 restarted")
	}
}

func TestRelayRestartBackoff(t *testing.T) {
	var r relayRestart
	long, short := time.Hour, 20*time.Second
	for i, c := range []struct {
		up   time.Duration
		want time.Duration
	}{
		// Isolated exits: about 1 s. Then doubling, capped at 1 min, even for a start that fails at once.
		{long, time.Second}, {short, time.Second},
		{short, 4 * time.Second}, {short, 8 * time.Second}, {short, 16 * time.Second}, {short, 32 * time.Second},
		{short, time.Minute}, {short, time.Minute}, {0, time.Minute},
		// Up for a while: the backoff starts over. A crash at startup never waits under 5 s.
		{long, time.Second}, {0, 5 * time.Second},
	} {
		if got := r.delay(c.up); got != c.want {
			t.Errorf("exit %d (up %s): delay %s, want %s", i+1, c.up, got, c.want)
		}
	}
	for i := range 100 { // back at the cap, and no overflow of the shift
		if d := r.delay(0); i >= 10 && d != time.Minute {
			t.Fatalf("delay %s after many exits", d)
		}
	}
}

// A server disabled in relay.json answers as an MCP server with no tools, to legacy and modern clients alike;
// a name not in relay.json stays a 404; enabled again, the real server takes over.
func TestDisabledStub(t *testing.T) {
	base, cfg, reg := configRelay(t, false)
	write := func(fake any) {
		t.Helper()
		if err := os.WriteFile(cfg, mustJSON(map[string]any{"mcpServers": map[string]any{"fake": fake}}), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := reg.reload(); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()

	// A session on the running server, with its GET stream: disabling the server tells it to re-list.
	write(fakeDef(t)) // configRelay's own entry needs ${HOME}, unset on Windows
	live := newSession(t, base)
	sctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	events := make(chan string, 8)
	req, _ := http.NewRequestWithContext(sctx, "GET", base+"/servers/fake/mcp", nil)
	req.Header.Set("Mcp-Session-Id", live)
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
	write(map[string]any{"command": "x", "enabled": false})
	select {
	case e := <-events:
		if !strings.Contains(e, "notifications/tools/list_changed") {
			t.Fatalf("unexpected event: %s", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("list_changed not received when the server was disabled")
	}
	if msgs, _ := post(t, base, live, `{"jsonrpc":"2.0","id":"re","method":"tools/list"}`); len(msgs) != 1 || string(msgs[0]["result"]) != `{"tools":[]}` {
		t.Fatalf("tools/list after disable: %v", msgs)
	}

	// Known legacy versions are echoed, anything else gets 2025-11-25.
	for asked, want := range map[string]string{"2024-11-05": "2024-11-05", "2099-01-01": "2025-11-25", "2026-07-28": "2025-11-25"} {
		msgs, _ := post(t, base, "", strings.Replace(initBody, "2025-06-18", asked, 1))
		if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), `"protocolVersion":"`+want+`"`) {
			t.Fatalf("initialize %s: %s expected, got %v", asked, want, msgs)
		}
	}

	// Legacy 2025-06-18 client: its version echoed, tools only, no instructions, a session id.
	msgs, sess := post(t, base, "", initBody)
	var got struct {
		ProtocolVersion string
		Capabilities    map[string]json.RawMessage
		ServerInfo      struct{ Name string }
		Instructions    *string
	}
	if len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &got) != nil || sess == "" || got.ProtocolVersion != "2025-06-18" ||
		len(got.Capabilities) != 1 || got.Capabilities["tools"] == nil || got.ServerInfo.Name != "fake" || got.Instructions != nil {
		t.Fatalf("initialize: session %q, %v", sess, msgs)
	}
	req = newPost(ctx, base, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	req.Header.Set("Mcp-Session-Id", sess)
	if _, resp := send(t, req); resp == nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification: %v", resp)
	}
	if msgs, _ := post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); len(msgs) != 1 || string(msgs[0]["result"]) != `{"tools":[]}` {
		t.Fatalf("tools/list: %v", msgs)
	}
	if msgs, _ := post(t, base, sess, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":0}}}`); len(msgs) != 1 ||
		!strings.Contains(string(msgs[0]["error"]), "-32601") || !strings.Contains(string(msgs[0]["error"]), "disabled") {
		t.Fatalf("tools/call: %v", msgs)
	}
	for method, want := range map[string]int{"GET": http.StatusMethodNotAllowed, "DELETE": http.StatusOK} {
		req, _ := http.NewRequest(method, base+"/servers/fake/mcp", nil)
		req.Header.Set("Mcp-Session-Id", sess)
		if _, resp := send(t, req); resp == nil || resp.StatusCode != want {
			t.Fatalf("%s: %d expected, got %v", method, want, resp)
		}
	}

	// Modern 2026-07-28 client: discover, then an empty tools/list with the 2026-07-28 result fields.
	msgs, _ = send(t, newModernPost(ctx, base, modernBody(`"d"`, "server/discover", "")))
	var d struct {
		SupportedVersions []string
		Capabilities      map[string]json.RawMessage
		Meta              map[string]struct{ Name string } `json:"_meta"`
		Instructions      *string
	}
	if len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &d) != nil || !slices.Equal(d.SupportedVersions, []string{"2026-07-28"}) ||
		len(d.Capabilities) != 1 || d.Meta["io.modelcontextprotocol/serverInfo"].Name != "fake" || d.Instructions != nil {
		t.Fatalf("discover: %v", msgs)
	}
	msgs, _ = send(t, newModernPost(ctx, base, modernBody("3", "tools/list", "")))
	for _, want := range []string{`"tools":[]`, `"resultType":"complete"`, `"ttlMs":0`} {
		if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), want) {
			t.Fatalf("modern tools/list without %s: %v", want, msgs)
		}
	}

	req, _ = http.NewRequest("POST", base+"/servers/nope/mcp", strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	if _, resp := send(t, req); resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown server: 404 expected, got %v", resp)
	}

	// Enabled again: the stub's session is unknown to the real server (404, the client re-initializes).
	write(fakeDef(t))
	req = newPost(ctx, base, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	req.Header.Set("Mcp-Session-Id", sess)
	if _, resp := send(t, req); resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("stub session after enable: 404 expected, got %v", resp)
	}
	if msgs, _ := post(t, base, newSession(t, base), `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`); len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), `"sleep"`) {
		t.Fatalf("real tools/list: %v", msgs)
	}
}

// historyTo sends the global activity log to day files in a temp dir, as the relay does. The returned func stops
// it; Cleanup does too, so the next tests record nothing.
func historyTo(tb testing.TB) (dir string, stop func()) {
	dir = tb.TempDir()
	activity.persist(dir, defaultHistoryDays)
	stop = sync.OnceFunc(func() {
		activity.mu.Lock()
		lines := activity.lines
		activity.lines = nil // a late event must not send on the closed channel: that panics even in a select
		activity.mu.Unlock()
		close(lines)
		<-activity.done
	})
	tb.Cleanup(stop) // before TempDir's: Windows cannot remove an open file
	return dir, stop
}

// historyEvents returns the event lines of server in the day files of dir, oldest first, and the files' content.
func historyEvents(t *testing.T, dir, server string) (events []eventRecord, raw string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "calls-*.jsonl")) // sorted by name: day order
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		raw += string(b)
		for _, l := range strings.Split(string(b), "\n") {
			var e eventRecord
			if json.Unmarshal([]byte(l), &e) == nil && e.Event != "" && e.Server == server {
				events = append(events, e)
			}
		}
	}
	return events, raw
}

// A server's wake, start, ready, crash and idle stop land in the day file, and its tool list with the names only.
func TestHistoryEvents(t *testing.T) {
	dir, stop := historyTo(t)
	def := fakeDef(t)
	def.IdleTimeout = "1s"
	s, base := newTestServerDef(t, def)
	a := newSession(t, base) // wakes the lazy server
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); len(msgs) != 1 || msgs[0]["result"] == nil {
		t.Fatalf("tools/list: %v", msgs)
	}
	post(t, base, a, `{"jsonrpc":"2.0","id":2,"method":"crash"}`)
	waitStatus(t, s, "restart after the crash", func(st serverStatus) bool { return st.Pid != 0 })
	waitStatus(t, s, "idle stop after the restart", isIdle)
	childState(t, base, a) // wakes it again

	// Events are queued after the state they describe is published, so wait until each one reached the day file
	// instead of assuming an order between them.
	want := []string{"wake", "start", "ready", "crash", "stop", "tools"}
	var events []eventRecord
	var kinds []string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		events, _ = historyEvents(t, dir, "fake")
		kinds = nil
		for _, e := range events {
			kinds = append(kinds, e.Event)
		}
		if !slices.ContainsFunc(want, func(w string) bool { return !slices.Contains(kinds, w) }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events %q, want each of %q", kinds, want)
		}
	}
	stop()
	events, raw := historyEvents(t, dir, "fake")
	for _, e := range events {
		switch {
		case e.Event == "tools":
			if !slices.Equal(e.Tools, []string{"sleep"}) || e.Bytes == 0 || e.Partial {
				t.Errorf("tools line: %+v", e)
			}
		case e.Event == "crash" && e.Detail != "code 3":
			t.Errorf("crash line: %+v", e)
		case e.Event == "stop" && e.Detail != "idle":
			t.Errorf("stop line: %+v", e)
		}
	}
	if strings.Contains(raw, "Waits N seconds") || strings.Contains(raw, "inputSchema") {
		t.Fatalf("tool descriptions in the history: %s", raw)
	}
}
