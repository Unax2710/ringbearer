package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

type bridgeRig struct {
	b    *bridge
	in   *io.PipeWriter
	msgs chan rpcMsg
	done chan struct{}
}

// startBridge runs a bridge on pipes, as Claude Desktop would on the process's stdin and stdout.
func startBridge(t *testing.T, url string) *bridgeRig {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r := &bridgeRig{in: inW, msgs: make(chan rpcMsg, 32), done: make(chan struct{}),
		b: &bridge{url: url, client: &http.Client{}, retryFor: 3 * time.Second, out: outW, inflight: map[string]context.CancelFunc{}}}
	go func() { r.b.run(inR); close(r.done) }()
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m rpcMsg
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Errorf("stdout line is not JSON: %q", sc.Text())
			}
			r.msgs <- m
		}
	}()
	t.Cleanup(func() { inW.Close() })
	return r
}

func (r *bridgeRig) send(line string) { io.WriteString(r.in, line+"\n") }

func (r *bridgeRig) next(t *testing.T) rpcMsg {
	t.Helper()
	select {
	case m := <-r.msgs:
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("no message from the bridge")
		return nil
	}
}

// reply skips notifications and returns the next reply.
func (r *bridgeRig) reply(t *testing.T) rpcMsg {
	t.Helper()
	for {
		if m := r.next(t); m["method"] == nil {
			return m
		}
	}
}

func (r *bridgeRig) initialize(t *testing.T) {
	t.Helper()
	r.send(strings.ReplaceAll(initBody, "\n", ""))
	if m := r.next(t); string(m["id"]) != "0" || !strings.Contains(string(m["result"]), "io.modelcontextprotocol/skills") {
		t.Fatalf("initialize: %v", m)
	}
	r.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timeout: " + what)
		}
	}
}

func TestBridge(t *testing.T) {
	s, base := newTestServer(t)
	r := startBridge(t, base+"/servers/fake/mcp")
	r.initialize(t)

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`) // SSE reply
	if m := r.next(t); string(m["id"]) != "1" || !strings.Contains(string(m["result"]), `"sleep"`) {
		t.Fatalf("tools/list: %v", m)
	}

	// A slow tools/call does not hold back a ping sent after it.
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":1}}}`)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`) // JSON reply
	if m := r.next(t); string(m["id"]) != "3" {
		t.Fatalf("the ping must come first: %v", m)
	}
	if m := r.next(t); string(m["id"]) != "2" || !strings.Contains(string(m["result"]), "finished") {
		t.Fatalf("tools/call: %v", m)
	}

	// Progress then the reply, in order, from the request's SSE stream.
	r.send(`{"jsonrpc":"2.0","id":4,"method":"echo","params":{"_meta":{"progressToken":"tok"},"value":"p"}}`)
	if m := r.next(t); string(m["method"]) != `"notifications/progress"` || !strings.Contains(string(m["params"]), `"tok"`) {
		t.Fatalf("progress: %v", m)
	}
	if m := r.next(t); string(m["id"]) != "4" {
		t.Fatalf("echo: %v", m)
	}

	// Notifications outside a request come through the GET stream.
	sid, _ := r.b.session()
	waitFor(t, "GET stream", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.sessions[sid] != nil && s.sessions[sid].stream != nil
	})
	r.send(`{"jsonrpc":"2.0","id":5,"method":"notify"}`)
	seen := map[string]bool{}
	for i := 0; i < 4; i++ {
		m := r.next(t)
		seen[string(m["method"])+string(m["id"])] = true
	}
	if !seen[`"notifications/tools/list_changed"`] || !seen["5"] {
		t.Fatalf("notify: %v", seen)
	}

	// stdin closed: the bridge exits and frees its relay session.
	r.in.Close()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge did not exit when stdin closed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[sid] != nil {
		t.Fatal("session not deleted")
	}
}

// serveRelay serves a fresh relay (new server, new sessions) on addr, like a restarted ringbearer.
func serveRelay(t *testing.T, addr string) (s *server, url string, stop func()) {
	t.Helper()
	var ln net.Listener
	var err error
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if ln, err = net.Listen("tcp", addr); err == nil || time.Now().After(end) {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	s = newServer("fake", fakeDef(t), io.Discard)
	go s.supervise()
	reg := &registry{servers: map[string]*server{"fake": s}, logDir: t.TempDir(), started: time.Now()}
	srv := &http.Server{Handler: newMux(reg, newGuard(defaultAddr, nil, ""))}
	go srv.Serve(ln)
	stop = func() { srv.Close(); s.stop() }
	t.Cleanup(stop)
	return s, "http://" + ln.Addr().String() + "/servers/fake/mcp", stop
}

func TestBridgeRelayRestart(t *testing.T) {
	s1, url, stop1 := serveRelay(t, "127.0.0.1:0")
	addr := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/servers/fake/mcp")
	r := startBridge(t, url)
	r.initialize(t)
	first, _ := r.b.session()

	// The relay forgot the session (404): transparent re-initialize, the request is retried once.
	s1.mu.Lock()
	clear(s1.sessions)
	s1.mu.Unlock()
	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if m := r.reply(t); string(m["id"]) != "1" || m["result"] == nil {
		t.Fatalf("after 404: %v", m)
	}
	second, _ := r.b.session()
	if second == first || second == "" {
		t.Fatalf("session not renewed: %q -> %q", first, second)
	}

	// The relay is down, then back on the same port as a new process: the pending request waits and goes through.
	stop1()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	time.Sleep(700 * time.Millisecond)
	s2, _, stop2 := serveRelay(t, addr)
	if m := r.reply(t); string(m["id"]) != "2" || m["result"] == nil {
		t.Fatalf("after restart: %v", m)
	}
	s2.mu.Lock()
	n := len(s2.sessions)
	s2.mu.Unlock()
	if n != 1 {
		t.Fatalf("the new relay must hold one session, has %d", n)
	}
	// The replayed initialize's reply was swallowed: the next reply is the ping's.
	r.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if m := r.reply(t); string(m["id"]) != "3" {
		t.Fatalf("expected the ping reply, got %v", m)
	}

	// Down for longer than retryFor: a JSON-RPC error, and the bridge keeps running.
	stop2()
	r.send(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	if m := r.reply(t); string(m["id"]) != "4" || !strings.Contains(string(m["error"]), "unreachable") {
		t.Fatalf("relay down: %v", m)
	}
	select {
	case <-r.done:
		t.Fatal("the bridge exited")
	default:
	}
}
