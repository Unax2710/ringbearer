package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A Streamable HTTP request cancelled by the client, to a child that honors the
// cancellation (never replies), must not stay in flight, or the idle stop never comes.
func TestStreamableCancelReleasesPending(t *testing.T) {
	for _, drop := range []bool{false, true} {
		name := "post kept open"
		if drop {
			name = "post dropped"
		}
		t.Run(name, func(t *testing.T) {
			def := fakeDef(t)
			def.IdleTimeout = "1s"
			s, base := newTestServerDef(t, def)
			a := newSession(t, base)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel) // before ts.Close, which waits for the open POST
			done := make(chan struct{})
			go func() {
				defer close(done)
				req := newPost(ctx, base, `{"jsonrpc":"2.0","id":1,"method":"hang"}`)
				req.Header.Set("Mcp-Session-Id", a)
				if resp, err := http.DefaultClient.Do(req); err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}()
			waitStatus(t, s, "hang forwarded", func(st serverStatus) bool { return st.InFlight == 1 })
			post(t, base, a, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
			waitFor(t, "cancellation routed to the child", func() bool { return childState(t, base, a).Cancelled == 1 })
			if drop {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("POST still open after the client dropped it")
				}
			}
			deadline := time.Now().Add(3 * time.Second)
			for s.status().InFlight != 0 {
				if time.Now().After(deadline) {
					ended := false
					select {
					case <-done:
						ended = true
					default:
					}
					t.Fatalf("cancelled request still in flight 3 s later: %+v (POST ended: %v)", s.status(), ended)
				}
				time.Sleep(20 * time.Millisecond)
			}
			waitStatus(t, s, "idle stop after the cancellation", isIdle)
		})
	}
}

// The POST of a cancelled request ends without a JSON-RPC body: 202 when the client accepts only JSON.
func TestStreamableCancelEndsJSONPost(t *testing.T) {
	s, base := newTestServer(t)
	a := newSession(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	got := make(chan int, 1)
	go func() {
		req := newPost(ctx, base, `{"jsonrpc":"2.0","id":1,"method":"hang"}`)
		req.Header.Set("Mcp-Session-Id", a)
		req.Header.Set("Accept", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- 0
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		got <- resp.StatusCode
	}()
	waitStatus(t, s, "hang forwarded", func(st serverStatus) bool { return st.InFlight == 1 })
	post(t, base, a, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	select {
	case code := <-got:
		if code != http.StatusAccepted {
			t.Fatalf("cancelled JSON POST ended with status %d, want 202", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled JSON POST still open 5 s later")
	}
}

// An unused Streamable HTTP session expires and its client gets 404;
// a session with an open GET stream or a request in flight is kept, however long it lasts.
func TestStreamableSessionsExpire(t *testing.T) {
	s, base := newTestServer(t)
	idle, streaming, busy := newSession(t, base), newSession(t, base), newSession(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // before ts.Close, which waits for the open GET and POST

	get, _ := http.NewRequestWithContext(ctx, "GET", base+"/servers/fake/mcp", nil)
	get.Header.Set("Mcp-Session-Id", streaming)
	resp, err := http.DefaultClient.Do(get)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET: %v %v", err, resp)
	}
	t.Cleanup(func() { resp.Body.Close() })
	go func() {
		req := newPost(ctx, base, `{"jsonrpc":"2.0","id":1,"method":"hang"}`)
		req.Header.Set("Mcp-Session-Id", busy)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	waitStatus(t, s, "hang forwarded", func(st serverStatus) bool { return st.InFlight == 1 })

	old := sessionTTL
	sessionTTL = 50 * time.Millisecond
	t.Cleanup(func() { sessionTTL = old })
	time.Sleep(200 * time.Millisecond)
	s.expireSessions()

	if st := s.status(); st.Sessions != 2 {
		t.Fatalf("want the streaming and busy sessions kept, the idle one purged: %d sessions", st.Sessions)
	}
	req := newPost(context.Background(), base, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	req.Header.Set("Mcp-Session-Id", idle)
	if _, resp := send(t, req); resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired session: want 404, got %v", resp)
	}
	childState(t, base, streaming) // fails the test unless the session still answers
	childState(t, base, busy)
}

// A Streamable HTTP client that asks for a known legacy version must get it back, not the
// child's. An unknown version still gets the child's (the fake child answers 2025-06-18).
func TestStreamableEchoesProtocolVersion(t *testing.T) {
	base := newTestRelay(t)
	for asked, want := range map[string]string{"2025-03-26": "2025-03-26", "2024-11-05": "2024-11-05", "2099-01-01": "2025-06-18"} {
		msgs, sess := post(t, base, "", strings.Replace(initBody, `"protocolVersion":"2025-06-18"`, `"protocolVersion":"`+asked+`"`, 1))
		var r struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if sess == "" || len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &r) != nil {
			t.Fatalf("initialize %s: session %q, reply %v", asked, sess, msgs)
		}
		if r.ProtocolVersion != want {
			t.Fatalf("asked %s, got protocolVersion %q, want %q", asked, r.ProtocolVersion, want)
		}
	}
}

// A second GET on the same Streamable HTTP session replaces the first one: the first stream ends instead of
// staying open with nothing to receive, and the session's notifications go to the second one. Refusing it
// would lock out a client back from a connection that died without a FIN.
func TestNewerGetStreamReplacesOlder(t *testing.T) {
	_, base := newTestServer(t)
	a := newSession(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	get := func() *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, "GET", base+"/servers/fake/mcp", nil)
		req.Header.Set("Mcp-Session-Id", a)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	first := get()
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first GET: %d", first.StatusCode)
	}
	firstEnded := make(chan struct{})
	go func() {
		io.Copy(io.Discard, first.Body)
		close(firstEnded)
	}()
	second := get()
	if second.StatusCode != http.StatusOK {
		t.Fatalf("second GET on the same session: 200 expected, got %d", second.StatusCode)
	}
	events := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(second.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				events <- d
			}
		}
	}()
	select {
	case <-firstEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the replaced GET stream is still open 5 s later")
	}

	post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"notify"}`)
	for timeout := time.After(5 * time.Second); ; {
		select {
		case e := <-events:
			if strings.Contains(e, "notifications/tools/list_changed") {
				return
			}
		case <-timeout:
			t.Fatal("the newer GET stream does not receive the session's notifications")
		}
	}
}

// A read-only tool whose server dies during the call is replayed once on the restarted server, and the
// activity shows it. A tool without readOnlyHint is never replayed: it may have run (a database write).
func TestReplayReadOnlyCall(t *testing.T) {
	def := fakeDef(t)
	def.Env["RELAY_FAKE_CRASH_DIR"] = t.TempDir()
	_, base := newTestServerDef(t, def)
	_, sess := post(t, base, "", strings.Replace(initBody, `"name":"test"`, `"name":"replayT"`, 1))
	if sess == "" {
		t.Fatal("initialize failed")
	}
	if msgs, _ := post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "lookcrash") {
		t.Fatalf("tools/list: %v", msgs)
	}
	seq0 := lastSeq()
	call := func(id int, tool string) rpcMsg {
		t.Helper()
		msgs, _ := post(t, base, sess, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, id, tool))
		if len(msgs) != 1 || string(msgs[0]["id"]) != fmt.Sprint(id) {
			t.Fatalf("%s: one reply with id %d expected, got %v", tool, id, msgs)
		}
		return msgs[0]
	}
	if m := call(2, "look"); !strings.Contains(string(m["result"]), "finished") {
		t.Fatalf("look: the replay's result expected, got %v", m)
	}
	// A server that dies during a tool call answers an isError result, not a protocol error.
	if m := call(3, "write"); !strings.Contains(toolResult(t, m), "not replayed") {
		t.Fatalf("write: not replayed expected, got %v", m)
	}
	if m := call(4, "lookcrash"); !strings.Contains(toolResult(t, m), "again after one replay") {
		t.Fatalf("lookcrash: one replay then an error expected, got %v", m)
	}
	want := strings.Join([]string{
		"replayT|1|fake|tools/call|look|replayed|0",
		"replayT|1|fake|tools/call|look|ok|0",
		"replayT|1|fake|tools/call|write|tool error|0",
		"replayT|1|fake|tools/call|lookcrash|replayed|0",
		"replayT|1|fake|tools/call|lookcrash|tool error|0",
	}, "\n")
	if got := brief(callsOf(t, base, seq0, "replayT", 5)); got != want {
		t.Fatalf("activity:\n%s\nwant\n%s", got, want)
	}
}
