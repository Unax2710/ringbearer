package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func lastSeq() int64 {
	activity.mu.Lock()
	defer activity.mu.Unlock()
	return activity.seq
}

func TestActivityRing(t *testing.T) {
	var a activityLog
	for range 600 {
		a.add(callRecord{Method: "x"}, nil)
	}
	if got, seq := a.since(0); len(got) != ringSize || got[0].Seq != 101 || got[len(got)-1].Seq != 600 || seq != 600 {
		t.Fatalf("since(0): %d calls, %d..%d, seq %d", len(got), got[0].Seq, got[len(got)-1].Seq, seq)
	}
	if got, _ := a.since(598); len(got) != 2 || got[0].Seq != 599 {
		t.Fatalf("since(598): %v", got)
	}
	// A dashboard still polling with the seq of a relay that has since restarted gets everything again.
	if got, _ := a.since(9999); len(got) != ringSize {
		t.Fatalf("since(future): %d calls", len(got))
	}
}

// The day files bring back the calls of the previous runs, the numbering goes on,
// and a line cut short by a crash loses only itself.
func TestActivityPersist(t *testing.T) {
	dir := t.TempDir()
	run := func() *activityLog {
		a := &activityLog{}
		a.persist(dir, defaultHistoryDays)
		return a
	}
	a := run()
	for _, m := range []string{"a", "b", "c"} {
		a.add(callRecord{Method: m, Server: "s"}, nil)
	}
	stopWriting(a)
	files := dayFiles(dir)
	if len(files) == 0 {
		t.Fatal("no day file")
	}
	f, err := os.OpenFile(filepath.Join(dir, files[len(files)-1]), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("\n" + `{"seq":4,"meth`) // the relay died in the middle of add
	f.Close()

	b := run()
	if got, seq := b.since(0); len(got) != 3 || seq != 3 || got[0].Method != "a" || got[2].Seq != 3 {
		t.Fatalf("after a restart: %+v, seq %d", got, seq)
	}
	b.add(callRecord{Method: "d"}, nil)
	if got, _ := b.since(3); len(got) != 1 || got[0].Seq != 4 || got[0].Method != "d" {
		t.Fatalf("the numbering goes on: %+v", got)
	}
	stopWriting(b)

	c := run()
	defer stopWriting(c)
	if got, seq := c.since(0); len(got) != 4 || seq != 4 || got[3].Method != "d" {
		t.Fatalf("the call after the cut line is kept: %+v, seq %d", got, seq)
	}
}

// stopWriting flushes and closes the history file (the relay itself never does: it exits).
func stopWriting(a *activityLog) {
	close(a.lines)
	<-a.done
}

// Method and tool names come from the clients: the per-method counters are clipped and capped.
func TestCallCountersBounded(t *testing.T) {
	s := &server{calls: map[string]int64{}}
	long := strings.Repeat("x", 1000)
	s.count("tools/call", msg{"params": json.RawMessage(`{"name":"` + long + `"}`)})
	s.count(long, msg{})
	for k := range s.calls {
		if len(k) > 64+1+128 {
			t.Errorf("a key of %d bytes", len(k))
		}
	}
	for i := range 2 * maxCallKeys {
		s.count("m"+strconv.Itoa(i), msg{})
	}
	if len(s.calls) != maxCallKeys+1 || s.calls["other"] != int64(maxCallKeys+2) {
		t.Errorf("%d keys, other=%d", len(s.calls), s.calls["other"])
	}
}

// callsOf waits until the activity log since seq holds n calls of client (records of other tests are skipped:
// a request of an earlier test may be recorded late) and returns them.
func callsOf(t *testing.T, base string, seq int64, client string, n int) []callRecord {
	t.Helper()
	var mine []callRecord
	for range 100 {
		resp, err := http.Get(base + "/admin/calls?since=" + strconv.FormatInt(seq, 10))
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ Calls []callRecord }
		json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		mine = nil
		for _, c := range out.Calls {
			if c.Client == client {
				mine = append(mine, c)
			}
		}
		if len(mine) >= n {
			return mine
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%d calls of %s, want %d: %+v", len(mine), client, n, mine)
	return nil
}

// brief is a call without its time and duration, to compare with an expected list.
func brief(calls []callRecord) string {
	var out []string
	for _, c := range calls {
		out = append(out, strings.Join([]string{c.Client, c.Version, c.Server, c.Method, c.Name, c.Status, strconv.Itoa(c.Code)}, "|"))
	}
	return strings.Join(out, "\n")
}

func TestActivity(t *testing.T) {
	s, base := newTestServer(t)
	seq0 := lastSeq()
	_, sess := post(t, base, "", strings.Replace(initBody, `"name":"test"`, `"name":"actA"`, 1))
	post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":0.1,"secret":"hunter2"}}}`)
	post(t, base, sess, `{"jsonrpc":"2.0","id":2,"method":"nope"}`)
	post(t, base, sess, `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"https://u:pw@h.example/x?token=s#f"}}`)
	post(t, base, sess, `{"jsonrpc":"2.0","id":4,"method":"ping"}`) // answered by the relay: not an activity entry
	post(t, base, sess, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"fail","arguments":{"seconds":0}}}`)
	// The client leaves before the answer.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	req := newPost(ctx, base, `{"jsonrpc":"2.0","id":6,"method":"echo","params":{"value":"slow","ms":1500}}`)
	req.Header.Set("Mcp-Session-Id", sess)
	http.DefaultClient.Do(req)
	cancel()
	// 2026-07-28: the client is in _meta.
	send(t, newModernPost(context.Background(), base, strings.Replace(modernBody("7", "tools/list", ""), `"name":"modern"`, `"name":"actM"`, 1)))
	// No clientInfo: the User-Agent names the client.
	req = newPost(context.Background(), base, `{"jsonrpc":"2.0","id":8,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{}}}`)
	req.Header.Set("User-Agent", "actUA/2.5 (test)")
	send(t, req)

	a := callsOf(t, base, seq0, "actA", 6)
	want := "actA|1|fake|initialize||ok|0\n" +
		"actA|1|fake|tools/call|sleep|ok|0\n" +
		"actA|1|fake|nope||error|-32601\n" +
		"actA|1|fake|resources/read|https://h.example/x|error|-32601\n" +
		"actA|1|fake|tools/call|fail|tool error|0\n" +
		"actA|1|fake|echo||cancelled|0"
	if got := brief(a); got != want {
		t.Fatalf("activity:\n%s\nwant:\n%s", got, want)
	}
	if a[1].Ms < 100 || a[1].Ms > 5000 {
		t.Fatalf("a 0.1 s tool call lasted %v ms", a[1].Ms)
	}
	raw, _ := json.Marshal(a)
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "pw") || strings.Contains(string(raw), "token") {
		t.Fatalf("arguments or URI secrets in the activity log: %s", raw)
	}
	// A failed tool call keeps its argument names, a successful one none.
	if strings.Join(a[4].ArgNames, ",") != "seconds" || a[1].ArgNames != nil {
		t.Fatalf("argument names: fail %q, sleep %q", a[4].ArgNames, a[1].ArgNames)
	}
	if got := brief(callsOf(t, base, seq0, "actM", 1)); got != "actM|1|fake|tools/list||ok|0" {
		t.Fatalf("2026-07-28 client: %s", got)
	}
	if got := brief(callsOf(t, base, seq0, "actUA", 1)); got != "actUA|2.5|fake|initialize||ok|0" {
		t.Fatalf("User-Agent client: %s", got)
	}
	if c := s.status().Clients["actA"]; c.Calls != 6 || c.Errors != 3 {
		t.Fatalf("per-client counters: %+v", s.status().Clients)
	}

	// Size, start of the error message and session: what tells calls apart without their arguments.
	for i, c := range a {
		if c.Session != sessionHash(sess) {
			t.Fatalf("call %d: session %q, want %q (initialize included)", i, c.Session, sessionHash(sess))
		}
	}
	if a[1].Bytes == 0 || a[2].Bytes == 0 || a[5].Bytes != 0 {
		t.Fatalf("bytes: %d (ok), %d (error), %d (cancelled)", a[1].Bytes, a[2].Bytes, a[5].Bytes)
	}
	if a[1].ErrorText != "" || a[2].ErrorText != "unknown method" || a[4].ErrorText != `finished after {"seconds":0}` {
		t.Fatalf("error texts: %q, %q, %q", a[1].ErrorText, a[2].ErrorText, a[4].ErrorText)
	}
	if ua := callsOf(t, base, seq0, "actUA", 1); ua[0].Session == "" || ua[0].Session == a[0].Session {
		t.Fatalf("another session: %q, first one %q", ua[0].Session, a[0].Session)
	}
	if m := callsOf(t, base, seq0, "actM", 1); m[0].Session != "" {
		t.Fatalf("2026-07-28 has no session: %q", m[0].Session)
	}
}

// A list answered while the server sleeps is marked cached; the call that wakes it carries the wait.
func TestActivityCachedAndWake(t *testing.T) {
	def := fakeDef(t)
	def.IdleTimeout = "1s"
	s, base := newTestServerDef(t, def)
	seq0 := lastSeq()
	_, sess := post(t, base, "", strings.Replace(initBody, `"name":"test"`, `"name":"actW"`, 1)) // starts the lazy server
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	post(t, base, sess, list) // fills the list cache
	waitStatus(t, s, "idle stop", isIdle)
	post(t, base, sess, list)
	post(t, base, sess, `{"jsonrpc":"2.0","id":2,"method":"state"}`)
	c := callsOf(t, base, seq0, "actW", 4)
	if c[0].Method != "initialize" || c[0].WakeMs <= 0 {
		t.Fatalf("the first initialize starts the server: %+v", c[0])
	}
	if c[1].Cached || c[2].Method != "tools/list" || !c[2].Cached || c[2].Bytes == 0 || c[2].WakeMs != 0 {
		t.Fatalf("list from the child, then answered asleep: %+v, %+v", c[1], c[2])
	}
	if c[3].Method != "state" || c[3].Cached || c[3].WakeMs <= 0 {
		t.Fatalf("the request that wakes the server: %+v", c[3])
	}
}

// persistActivity sends the global activity log to day files, as the relay does. The returned func stops
// it and returns the files' content; other tests' late calls may be in it too.
func persistActivity(tb testing.TB) func() []byte {
	dir := tb.TempDir()
	activity.persist(dir, defaultHistoryDays)
	stop := sync.OnceValue(func() []byte {
		activity.mu.Lock()
		lines := activity.lines
		activity.lines = nil // a late record must not send on the closed channel: that panics even in a select
		activity.mu.Unlock()
		close(lines)
		<-activity.done
		return historyBytes(dir)
	})
	tb.Cleanup(func() { stop() }) // before TempDir's: Windows cannot remove an open file
	return stop
}

// argsHash: same tool and arguments, same hash, whatever the key order, spacing or progress token. In the file only,
// never on a replayed call or outside tools/call, and the arguments themselves are never written.
func TestHistoryArgsHash(t *testing.T) {
	stop := persistActivity(t)
	seq0 := lastSeq()
	s := &server{name: "hashed", clients: map[string]clientCount{}}
	sess := &session{client: "h"}
	r := httptest.NewRequest("POST", "/servers/hashed/mcp", nil)
	rec := func(method, status, params string) {
		s.record(sess, r, msg{"params": json.RawMessage(params)}, method, time.Now(), callEnd{status: status})
	}
	rec("tools/call", "ok", `{"name":"q","arguments":{"sql":"hunter2","n":10000000000000001}}`)
	rec("tools/call", "ok", `{"_meta":{"progressToken":7}, "arguments":{ "n":10000000000000001, "sql":"hunter2" },"name":"q"}`)
	rec("tools/call", "ok", `{"name":"q","arguments":{"sql":"hunter2","n":10000000000000000}}`) // same float64
	rec("tools/call", "ok", `{"name":"r","arguments":{"sql":"hunter2","n":10000000000000001}}`)
	rec("tools/call", "replayed", `{"name":"q","arguments":{"sql":"hunter2","n":10000000000000001}}`)
	rec("prompts/get", "ok", `{"name":"q","arguments":{"sql":"hunter2","n":10000000000000001}}`)
	raw := stop()
	var h []string
	for _, l := range strings.Split(string(raw), "\n") {
		var c callRecord
		if json.Unmarshal([]byte(l), &c) == nil && c.Server == "hashed" {
			h = append(h, c.ArgsHash)
		}
	}
	if len(h) != 6 || len(h[0]) != 16 || h[1] != h[0] || h[2] == h[0] || h[3] == h[0] || h[4] != "" || h[5] != "" {
		t.Fatalf("hashes: %q", h)
	}
	if strings.Contains(string(raw), "hunter2") {
		t.Fatalf("arguments in the history file: %s", raw)
	}
	ring, _ := activity.since(seq0)
	for _, c := range ring {
		if c.ArgsHash != "" {
			t.Fatalf("argsHash on the dashboard: %+v", c)
		}
	}
}

// The argsHash key survives a restart: the same arguments keep the same hash from one run to the next.
func TestHistorySaltKept(t *testing.T) {
	dir := t.TempDir()
	run := func() string {
		a := &activityLog{}
		a.persist(dir, defaultHistoryDays)
		a.add(callRecord{Method: "tools/call"}, json.RawMessage(`{"name":"q","arguments":{"n":1}}`))
		stopWriting(a)
		b := historyBytes(dir)
		var c callRecord
		json.Unmarshal(b[strings.LastIndex(string(b), "\n")+1:], &c)
		return c.ArgsHash
	}
	if h1, h2 := run(), run(); h1 == "" || h2 != h1 {
		t.Fatalf("hash before and after a restart: %q, %q", h1, h2)
	}
	st, err := os.Stat(filepath.Join(dir, "calls.salt"))
	if err != nil || st.Size() != 32 {
		t.Fatalf("calls.salt: %v %v", st, err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("calls.salt is readable by others: %v", st.Mode())
	}
}

// An error message is cut at 200 characters, never inside one.
func TestErrorText(t *testing.T) {
	if got := errorText("boom"); got != "boom" {
		t.Fatalf("short message: %q", got)
	}
	x := strings.Repeat("x", 199)
	if got := errorText(x + strings.Repeat("€", 10)); got != x+"€" || !utf8.ValidString(got) {
		t.Fatalf("cut: %q", got)
	}
	if e := strings.Repeat("é", 200); errorText(e) != e {
		t.Fatal("exactly 200 characters must be kept whole")
	}
}

// The cost a tools/call pays for its activity record with the history file on. The writer cannot keep up with
// 2000 records in a row: past the channel's 1024 lines, the run also measures the dropped-line path.
func BenchmarkRecord(b *testing.B) {
	persistActivity(b)
	s := &server{name: "bench", clients: map[string]clientCount{}}
	sess := &session{client: "bench", clientVer: "1", hash: sessionHash("bench")}
	r := httptest.NewRequest("POST", "/servers/bench/mcp", nil)
	m := msg{"params": json.RawMessage(`{"name":"run_select","arguments":{"db":"test","sql":"select top 10 * from t"}}`)}
	e := callEnd{status: "ok", bytes: 2048}
	b.ReportAllocs()
	for b.Loop() {
		s.record(sess, r, m, "tools/call", time.Now(), e)
	}
}

func TestActivityNeedsToken(t *testing.T) {
	base := guardedRelay(t, newGuard(defaultAddr, nil, "t0ken"))
	resp, err := http.Get(base + "/admin/calls")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/admin/calls without the token: HTTP %d", resp.StatusCode)
	}
}

// sseEvents reads an SSE stream into a channel of "event data" pairs.
func sseEvents(body io.Reader) chan [2]string {
	ch := make(chan [2]string, 64)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(body)
		var ev, data string
		for sc.Scan() {
			switch l := sc.Text(); {
			case strings.HasPrefix(l, "event: "):
				ev = l[7:]
			case strings.HasPrefix(l, "data: "):
				data = l[6:]
			case l == "" && data != "":
				ch <- [2]string{ev, data}
				ev, data = "", ""
			}
		}
	}()
	return ch
}

func next(t *testing.T, ch chan [2]string) [2]string {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(10 * time.Second):
		t.Fatal("no SSE event within 10 s")
		return [2]string{}
	}
}

type sseClient struct {
	t        *testing.T
	endpoint string
	id       string
	events   chan [2]string
	close    context.CancelFunc
}

// openSSE opens a legacy SSE stream and reads its endpoint event.
func openSSE(t *testing.T, base string) *sseClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/servers/fake/sse", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	c := &sseClient{t: t, events: sseEvents(resp.Body), close: cancel}
	e := next(t, c.events)
	if e[0] != "endpoint" || !strings.HasPrefix(e[1], "/servers/fake/sse?sessionId=") {
		t.Fatalf("first event: %v", e)
	}
	// Resolved against the stream's URL, as clients do.
	u, _ := url.Parse(base + "/servers/fake/sse")
	ref, _ := url.Parse(e[1])
	c.endpoint, c.id = u.ResolveReference(ref).String(), ref.Query().Get("sessionId")
	return c
}

func postTo(t *testing.T, target, body string) int {
	t.Helper()
	r, _ := http.NewRequest("POST", target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// expect posts body and checks that the next message on the stream contains want.
func (c *sseClient) expect(body, want string) {
	c.t.Helper()
	if code := postTo(c.t, c.endpoint, body); code != http.StatusAccepted {
		c.t.Fatalf("POST %s: HTTP %d", body, code)
	}
	if e := next(c.t, c.events); e[0] != "message" || !strings.Contains(e[1], want) {
		c.t.Fatalf("after %s: %v, want %s", body, e, want)
	}
}

func TestLegacySSE(t *testing.T) {
	s, base := newTestServer(t)
	seq0 := lastSeq()
	a, b := openSSE(t, base), openSSE(t, base)
	a.expect(strings.Replace(initBody, `"name":"test"`, `"name":"sseA"`, 1), `"serverInfo"`)
	// A 2024-11-05 client gets its own version back, or it would disconnect.
	b.expect(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"sseB","version":"1"}}}`,
		`"protocolVersion":"2024-11-05"`)
	postTo(t, a.endpoint, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	a.expect(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, `"sleep"`)
	a.expect(`{"jsonrpc":"2.0","id":2,"method":"ping"}`, `"result":{}`)
	a.expect(`{"jsonrpc":"2.0","id":3,"method":"echo","params":{"_meta":{"progressToken":"p"},"value":"v"}}`, `"progressToken":"p"`)
	if e := next(t, a.events); !strings.Contains(e[1], `"id":3`) || !strings.Contains(e[1], `"v"`) {
		t.Fatalf("echo reply: %v", e)
	}

	// Two sessions at once, same request id: each stream gets its own reply.
	postTo(t, a.endpoint, `{"jsonrpc":"2.0","id":4,"method":"echo","params":{"value":"A","ms":200}}`)
	postTo(t, b.endpoint, `{"jsonrpc":"2.0","id":4,"method":"echo","params":{"value":"B","ms":50}}`)
	if ea, eb := next(t, a.events), next(t, b.events); !strings.Contains(ea[1], `"A"`) || !strings.Contains(eb[1], `"B"`) {
		t.Fatalf("crossed replies: %v / %v", ea, eb)
	}

	// A cancelled request ends at once: nothing in flight is left behind on the long-lived stream.
	postTo(t, a.endpoint, `{"jsonrpc":"2.0","id":5,"method":"echo","params":{"value":"long","ms":3000}}`)
	time.Sleep(100 * time.Millisecond)
	postTo(t, a.endpoint, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`)
	a.expect(`{"jsonrpc":"2.0","id":6,"method":"ping"}`, `"id":6`) // no reply to 5 comes first
	if st := s.status(); st.InFlight != 0 {
		t.Fatalf("in flight after the cancellation: %d", st.InFlight)
	}

	calls := callsOf(t, base, seq0, "sseA", 5)
	if got := brief(calls); got != "sseA|1|fake|initialize||ok|0\n"+
		"sseA|1|fake|tools/list||ok|0\nsseA|1|fake|echo||ok|0\nsseA|1|fake|echo||ok|0\nsseA|1|fake|echo||cancelled|0" {
		t.Fatalf("SSE activity:\n%s", got)
	}
	for _, c := range calls {
		if c.Session != sessionHash(a.id) {
			t.Fatalf("SSE session %q, want %q", c.Session, sessionHash(a.id))
		}
	}

	// Past the cap, a request is refused with an error instead of holding one more goroutine.
	for i := range maxSSERunning + 1 {
		postTo(t, b.endpoint, `{"jsonrpc":"2.0","id":`+strconv.Itoa(100+i)+`,"method":"echo","params":{"value":"x","ms":2000}}`)
	}
	if e := next(t, b.events); !strings.Contains(e[1], `"id":132`) || !strings.Contains(e[1], "in flight") {
		t.Fatalf("over the cap: %v", e)
	}
	// initialize counts too: it may wait for the child to start.
	postTo(t, b.endpoint, `{"jsonrpc":"2.0","id":200,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"sseB","version":"1"}}}`)
	if e := next(t, b.events); !strings.Contains(e[1], `"id":200`) || !strings.Contains(e[1], "in flight") {
		t.Fatalf("initialize over the cap: %v", e)
	}

	// An SSE session is not a Streamable HTTP session.
	req := newPost(context.Background(), base, `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`)
	req.Header.Set("Mcp-Session-Id", a.id)
	if _, resp := send(t, req); resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("SSE session id on /mcp: %v", resp)
	}
	if code := postTo(t, base+"/servers/fake/sse?sessionId=nope", `{"jsonrpc":"2.0","id":8,"method":"tools/list"}`); code != http.StatusNotFound {
		t.Fatalf("unknown session: HTTP %d", code)
	}
	a.close() // the stream closes: its session goes
	for i := 0; postTo(t, a.endpoint, `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`) != http.StatusNotFound; i++ {
		if i == 50 {
			t.Fatal("session still alive after its stream closed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Only the names of a tool call's arguments are kept: [] when it has none, nil when they cannot be read.
func TestArgNamesOf(t *testing.T) {
	if got := argNamesOf(json.RawMessage(`{"name":"q","arguments":{"sql":"hunter2","db":"x"}}`)); strings.Join(got, ",") != "db,sql" {
		t.Errorf("names %q, want db,sql", got)
	}
	if got := argNamesOf(json.RawMessage(`{"name":"q"}`)); got == nil || len(got) != 0 {
		t.Errorf("no arguments: %#v, want []", got)
	}
	if got := argNamesOf(json.RawMessage(`{"name":"q","arguments":"x"}`)); got != nil {
		t.Errorf("unreadable arguments: %#v, want nil", got)
	}
}
