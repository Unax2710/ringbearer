package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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
	t.Helper()
	b, err := newBridge(options{addr: strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/servers/fake/mcp")}, "fake")
	if err != nil || b.url != url {
		t.Fatalf("newBridge: %v %+v", err, b)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	b.retryFor, b.out = 3*time.Second, outW
	r := &bridgeRig{b: b, in: inW, msgs: make(chan rpcMsg, 32), done: make(chan struct{})}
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
func serveRelay(t *testing.T, addr string) (s *server, reg *registry, url string, stop func()) {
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
	reg = &registry{servers: map[string]*server{"fake": s}, logDir: t.TempDir(), started: time.Now()}
	srv := &http.Server{Handler: newMux(reg, newGuard(defaultAddr, nil, ""))}
	go srv.Serve(ln)
	stop = func() { srv.Close(); s.stop() }
	t.Cleanup(stop)
	return s, reg, "http://" + ln.Addr().String() + "/servers/fake/mcp", stop
}

func TestBridgeRelayRestart(t *testing.T) {
	s1, _, url, stop1 := serveRelay(t, "127.0.0.1:0")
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
	s2, _, _, stop2 := serveRelay(t, addr)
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

func TestNewBridgeTokenAndTLS(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	b, err := newBridge(options{addr: defaultAddr, tokenFile: tok}, "my server")
	if err != nil || b.token != "s3cret" || b.url != "http://127.0.0.1:8802/servers/my%20server/mcp" {
		t.Fatalf("token file: %v %+v", err, b)
	}
	t.Setenv("RB_TEST_TOKEN", "fromenv")
	if b, err = newBridge(options{addr: defaultAddr, tokenEnv: "RB_TEST_TOKEN"}, "x"); err != nil || b.token != "fromenv" {
		t.Fatalf("token env: %v %+v", err, b)
	}
	// A token never goes over plain HTTP to another machine; a wildcard -addr is dialed on loopback.
	if _, err := newBridge(options{addr: "192.0.2.1:8802", tokenEnv: "RB_TEST_TOKEN"}, "x"); err == nil || !strings.Contains(err.Error(), "plain HTTP") || strings.Contains(err.Error(), "loopback") {
		t.Fatalf("token over plain HTTP to a remote address: %v", err)
	}
	local := []options{{addr: "0.0.0.0:8802", tokenEnv: "RB_TEST_TOKEN"}, {addr: "[::1]:8802", tokenEnv: "RB_TEST_TOKEN"}, {addr: "192.0.2.1:8802", tokenEnv: "RB_NO_SUCH_VAR"}}
	// A relay bound on this host's LAN address: the token does not leave the machine either.
	ifs, _ := net.InterfaceAddrs()
	for _, ia := range ifs {
		if n, ok := ia.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			local = append(local, options{addr: net.JoinHostPort(n.IP.String(), "8802"), tokenEnv: "RB_TEST_TOKEN"})
			break
		}
	}
	for _, o := range local {
		if _, err := newBridge(o, "x"); err != nil {
			t.Errorf("%+v: %v", o, err)
		}
	}
	if tr := b.client.Transport.(*http.Transport); tr.Proxy != nil {
		t.Error("a token over plain HTTP must not go through a proxy")
	}
	req, _ := http.NewRequest(http.MethodGet, "http://h/", nil)
	if b.headers(req, ""); req.Header.Get("Authorization") != "Bearer fromenv" {
		t.Fatalf("Authorization: %q", req.Header.Get("Authorization"))
	}

	// -tls-cert pins the relay's certificate, whatever name it was issued for.
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer ts.Close()
	writePEM := func(name string, der []byte) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
		return p
	}
	addr := strings.TrimPrefix(ts.URL, "https://")
	b, err = newBridge(options{addr: addr, tlsCert: writePEM("relay.pem", ts.Certificate().Raw)}, "x")
	if err != nil || !strings.HasPrefix(b.url, "https://") {
		t.Fatalf("tls: %v %+v", err, b)
	}
	if resp, err := b.client.Get(ts.URL); err != nil || resp.Body.Close() != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("the pinned certificate must be accepted: %v", err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	b, _ = newBridge(options{addr: addr, tlsCert: writePEM("other.pem", der)}, "x")
	if _, err := b.client.Get(ts.URL); err == nil || !strings.Contains(err.Error(), "-tls-cert") {
		t.Fatalf("another certificate must be refused: %v", err)
	}
}

// fakeConn records writes; only its remote address is real.
type fakeConn struct {
	net.Conn
	remote net.Addr
	wrote  bool
	closed bool
}

func (c *fakeConn) RemoteAddr() net.Addr { return c.remote }

func (c *fakeConn) Write(p []byte) (int, error) {
	c.wrote = true
	return len(p), nil
}

func (c *fakeConn) Close() error {
	c.closed = true
	return nil
}

func TestOnInterface(t *testing.T) {
	eth := net.Interface{Index: 2, Name: "eth0"}
	for _, c := range []struct {
		ip, zone string
		want     bool
	}{
		{"169.254.1.1", "", true}, // IPv4 link-local has no zone
		{"192.168.1.5", "", true},
		{"2001:db8::1", "", true},
		{"fe80::1", "eth0", true},
		{"fe80::1", "2", true}, // Windows may give the interface index
		{"fe80::1", "", false},
		{"fe80::1", "eth1", false},
	} {
		if got := onInterface(net.ParseIP(c.ip), c.zone, eth); got != c.want {
			t.Errorf("%s%%%s: %v, want %v", c.ip, c.zone, got, c.want)
		}
	}
}

// Every connection that would carry the token in clear is checked: a peer that is not this machine is closed
// before anything is written, whatever the name resolved to when the bridge started.
func TestLocalOnly(t *testing.T) {
	type peer struct {
		ip   string
		zone string
		ok   bool
	}
	peers := []peer{{"127.0.0.1", "", true}, {"::1", "", true}, {"192.0.2.1", "", false}, {"fe80::1", "no-such-interface", false}}
	// A link-local address of this machine counts only with the zone of its own interface.
	ifs, _ := net.Interfaces()
	for _, ifi := range ifs {
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.IsLinkLocalUnicast() && n.IP.To4() == nil && len(peers) == 4 {
				peers = append(peers, peer{n.IP.String(), ifi.Name, true}, peer{n.IP.String(), "no-such-interface", false})
			}
		}
	}
	for _, p := range peers {
		conn := &fakeConn{remote: &net.TCPAddr{IP: net.ParseIP(p.ip), Port: 8802, Zone: p.zone}}
		dial := localOnly(func(context.Context, string, string) (net.Conn, error) { return conn, nil })
		got, err := dial(context.Background(), "tcp", "relay.example:8802")
		if (err == nil) != p.ok || conn.closed == p.ok || (got != nil) != p.ok {
			t.Errorf("%s%%%s: err %v, closed %v", p.ip, p.zone, err, conn.closed)
		}
	}

	conn := &fakeConn{remote: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 8802}}
	tr := &http.Transport{DialContext: localOnly(func(context.Context, string, string) (net.Conn, error) { return conn, nil })}
	req, _ := http.NewRequest(http.MethodPost, "http://relay.example:8802/servers/x/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer s3cret")
	if _, err := tr.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "plain HTTP") || conn.wrote || !conn.closed {
		t.Fatalf("err %v, wrote %v, closed %v", err, conn.wrote, conn.closed)
	}
}

func TestSSEMultiline(t *testing.T) {
	resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader("event: message\ndata: {\"a\":\r\ndata: 1}\r\n\r\n: keepalive\n\ndata:{\"b\":2}\n\n"))}
	var got []string
	messages(resp, func(m []byte) { got = append(got, string(m)) })
	if want := []string{"{\"a\":\n1}", `{"b":2}`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q", got)
	}
	var out strings.Builder
	(&bridge{out: &out}).write([]byte(got[0]))
	if out.String() != "{\"a\":1}\n" {
		t.Fatalf("stdout: %q", out.String())
	}
}

func TestBridgeCallNotResent(t *testing.T) {
	s1, _, url, stop1 := serveRelay(t, "127.0.0.1:0")
	addr := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/servers/fake/mcp")
	r := startBridge(t, url)
	r.initialize(t)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":2}}}`)
	waitFor(t, "call forwarded", func() bool {
		s1.mu.Lock()
		defer s1.mu.Unlock()
		return s1.calls["tools/call:sleep"] == 1
	})
	stop1()
	s2, _, _, _ := serveRelay(t, addr)
	if m := r.reply(t); string(m["id"]) != "1" || m["error"] == nil {
		t.Fatalf("the caller must get an error: %v", m)
	}
	// Give a wrong resend every chance to show up.
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if m := r.reply(t); string(m["id"]) != "2" {
		t.Fatalf("tools/list: %v", m)
	}
	s2.mu.Lock()
	defer s2.mu.Unlock()
	if n := s2.calls["tools/call:sleep"]; n != 0 {
		t.Fatalf("the call ran again on the new relay (%d)", n)
	}
}

func TestBridgeCancelWithSession(t *testing.T) {
	s, base := newTestServer(t)
	r := startBridge(t, base+"/servers/fake/mcp")
	r.initialize(t)
	sid, _ := r.b.session()
	r.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":1}}}`)
	inflight := func() int { r.b.mu.Lock(); defer r.b.mu.Unlock(); return len(r.b.inflight) }
	waitFor(t, "call forwarded to the server", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.calls["tools/call:sleep"] == 1
	})
	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`)
	waitFor(t, "POST dropped", func() bool { return inflight() == 0 })
	waitFor(t, "cancellation routed to the server", func() bool { return childState(t, base, sid).Cancelled == 1 })
	// No answer, not even an error, for the cancelled request.
	time.Sleep(1500 * time.Millisecond)
	r.send(`{"jsonrpc":"2.0","id":8,"method":"ping"}`)
	if m := r.next(t); string(m["id"]) != "8" {
		t.Fatalf("expected only the ping reply, got %v", m)
	}
}

func TestBridgeSessionless(t *testing.T) {
	s, base := newTestServer(t)
	r := startBridge(t, base+"/servers/fake/mcp")
	r.send("not json")
	if m := r.next(t); m["result"] != nil || !strings.Contains(string(m["error"]), "-32700") {
		t.Fatalf("parse error: %v", m)
	}
	r.send(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if m := r.next(t); m["result"] != nil || !strings.Contains(string(m["error"]), "-32600") {
		t.Fatalf("batch: %v", m)
	}
	// A JSON-RPC error carried by HTTP 400 reaches the client unchanged.
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"1999-01-01"}}}`)
	if m := r.next(t); string(m["id"]) != "2" || !strings.Contains(string(m["error"]), "-32022") || !strings.Contains(string(m["error"]), "supported") {
		t.Fatalf("unsupported version: %v", m)
	}
	// 2026-07-28: closing the stream is the cancellation.
	r.send(modernBody("9", "echo", `"value":"x","ms":5000`))
	// Not InFlight: the relay's own initialize of the child counts there too.
	waitFor(t, "echo forwarded", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.calls["echo"] == 1
	})
	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9}}`)
	a := newSession(t, base)
	waitFor(t, "cancellation on the server side", func() bool { return childState(t, base, a).Cancelled == 1 })
	r.send(modernBody("10", "ping", ""))
	if m := r.next(t); string(m["id"]) != "10" {
		t.Fatalf("expected only the ping reply, got %v", m)
	}
}

func TestBridgeListenReinit(t *testing.T) {
	_, _, url, stop1 := serveRelay(t, "127.0.0.1:0")
	addr := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/servers/fake/mcp")
	r := startBridge(t, url)
	r.initialize(t)
	stop1()
	// No request from the client: the GET stream alone finds the new relay, gets 404, and opens a new session.
	s2, _, _, _ := serveRelay(t, addr)
	waitFor(t, "GET stream on the new relay", func() bool {
		s2.mu.Lock()
		defer s2.mu.Unlock()
		for _, ss := range s2.sessions {
			if ss.stream != nil {
				return true
			}
		}
		return false
	})
}

func TestBridgeServerGone(t *testing.T) {
	s, reg, url, _ := serveRelay(t, "127.0.0.1:0")
	r := startBridge(t, url)
	r.initialize(t)
	reg.mu.Lock()
	delete(reg.servers, "fake")
	reg.mu.Unlock()
	start := time.Now()
	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if m := r.reply(t); string(m["id"]) != "1" || !strings.Contains(string(m["error"]), "not in the relay's config") {
		t.Fatalf("removed server: %v", m)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("answered after %v: no retry loop expected", d)
	}
	reg.mu.Lock()
	reg.servers["fake"] = s
	reg.mu.Unlock()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if m := r.reply(t); string(m["id"]) != "2" || m["result"] == nil {
		t.Fatalf("server back: %v", m)
	}
}

// A disabled server: the bridge connects with no tools, stops its GET stream on the stub's 405, and finds the
// real server once it is enabled again (404 on the stub's session, transparent re-initialize).
func TestBridgeServerDisabled(t *testing.T) {
	s, reg, url, _ := serveRelay(t, "127.0.0.1:0")
	reg.mu.Lock()
	delete(reg.servers, "fake")
	reg.disabled = map[string]bool{"fake": true}
	reg.mu.Unlock()
	r := startBridge(t, url)
	r.send(strings.ReplaceAll(initBody, "\n", ""))
	if m := r.reply(t); string(m["id"]) != "0" || !strings.Contains(string(m["result"]), `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("initialize: %v", m)
	}
	r.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if m := r.reply(t); string(m["id"]) != "1" || string(m["result"]) != `{"tools":[]}` {
		t.Fatalf("tools/list: %v", m)
	}
	listening := func() bool {
		r.b.mu.Lock()
		defer r.b.mu.Unlock()
		return r.b.listening
	}
	waitFor(t, "the GET loop stops on 405", func() bool { return !listening() })

	reg.mu.Lock()
	reg.servers["fake"] = s
	reg.disabled = nil
	reg.mu.Unlock()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if m := r.reply(t); string(m["id"]) != "2" || !strings.Contains(string(m["result"]), `"sleep"`) {
		t.Fatalf("enabled again: %v", m)
	}
	waitFor(t, "the GET loop starts again", listening)
}

// lockedLog is a log output the test reads while the bridge writes to it.
type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A failing GET stream is retried after 1 s, 2 s, 4 s...: a 200 that closes at once delivered nothing and does not
// count as a recovery; one that delivered something (here the keepalive) brings the delay back to 1 s. The failure
// and the recovery are logged once each, not once per attempt.
func TestBridgeListenBackoff(t *testing.T) {
	var mu sync.Mutex
	var gets []time.Time
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gets = append(gets, time.Now())
		n := len(gets)
		mu.Unlock()
		switch {
		case n <= 2:
			http.Error(w, "busy", http.StatusServiceUnavailable)
		case n == 3: // a stream that ends before sending anything
			w.Header().Set("Content-Type", "text/event-stream")
		case n == 4: // a stream that works, then ends
			startSSE(w)
			keepalive(w)
		default:
			startSSE(w)
			flush(w)
			<-r.Context().Done()
		}
	}))
	t.Cleanup(ts.Close)
	out := &lockedLog{}
	old := log.Writer()
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(old) })
	b, err := newBridge(options{addr: strings.TrimPrefix(ts.URL, "http://")}, "fake")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // before ts.Close: it waits for the open stream
	b.ctx = ctx
	go b.listenLoop()

	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		mu.Lock()
		n := len(gets)
		mu.Unlock()
		if n >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d GET(s) in 20 s, want 5", n)
		}
	}
	mu.Lock()
	var gaps []time.Duration
	for i := 1; i < 5; i++ {
		gaps = append(gaps, gets[i].Sub(gets[i-1]))
	}
	mu.Unlock()
	if gaps[0] < 900*time.Millisecond || gaps[1] < 1800*time.Millisecond || gaps[2] < 3600*time.Millisecond || gaps[3] >= 3*time.Second {
		t.Errorf("delays between attempts %v, want about 1 s, 2 s, 4 s (an empty 200 is no recovery), then 1 s again", gaps)
	}
	logs := out.String()
	if n := strings.Count(logs, "notification stream failing (503"); n != 1 {
		t.Errorf("%d failure line(s), want 1:\n%s", n, logs)
	}
	if n := strings.Count(logs, "notification stream restored"); n != 1 {
		t.Errorf("%d recovery line(s), want 1:\n%s", n, logs)
	}
}
