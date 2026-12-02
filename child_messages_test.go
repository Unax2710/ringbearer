package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// slowClient is the ResponseWriter of a client that reads nothing until gate is closed.
type slowClient struct {
	gate chan struct{}
	h    http.Header
	mu   sync.Mutex
	got  strings.Builder
}

func (c *slowClient) Header() http.Header { return c.h }
func (c *slowClient) WriteHeader(int)     {}
func (c *slowClient) Write(b []byte) (int, error) {
	<-c.gate
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got.Write(b)
}

func (c *slowClient) received() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got.String()
}

// A burst of notifications/message fills a slow client's GET stream; the tools/list_changed
// that follows must still reach it once it catches up, or it keeps a stale tool list.
func TestListChangedKeptOnFullStream(t *testing.T) {
	s := newServer("fake", serverDef{}, io.Discard)
	sess := &session{byOrig: map[string]int64{}, lastSeen: time.Now()}
	s.sessions["a"] = sess
	c := &slowClient{gate: make(chan struct{}), h: http.Header{}}
	open := sync.OnceFunc(func() { close(c.gate) })
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/servers/fake/mcp", nil).WithContext(ctx)
	req.Header.Set("Mcp-Session-Id", "a")
	done := make(chan struct{})
	go func() { s.get(c, req); close(done) }()
	t.Cleanup(func() { open(); cancel(); <-done })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		opened := sess.stream != nil
		s.mu.Unlock()
		if opened {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("GET stream not open")
		}
	}

	for i := range 100 {
		s.fromChild([]byte(`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"` + strconv.Itoa(i) + `"}}`))
	}
	s.fromChild([]byte(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`))
	open() // the client catches up
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(c.received(), "notifications/tools/list_changed"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("tools/list_changed dropped behind 100 notifications/message on a slow client's GET stream: %d events received",
				strings.Count(c.received(), "event: message"))
		}
	}
}

// The answer to a request of a child that died meanwhile must not reach the restarted child,
// which may take its id for one of its own requests. End to end it takes the answering goroutine to be scheduled
// after the restart, which no test can force: answerChild is called directly with the dead child's stdin.
func TestLateAnswerNotSentToNewChild(t *testing.T) {
	s := newServer("fake", serverDef{}, io.Discard)
	var dead, current bytes.Buffer
	s.stdin = &current
	ping := msg{"jsonrpc": v2, "id": json.RawMessage(`1`), "method": mustJSON("ping")}
	s.answerChild(ping, "ping", &dead)
	if current.Len() != 0 || dead.Len() != 0 {
		t.Fatalf("answer to a dead child's request written: new child got %q, dead one %q", current.String(), dead.String())
	}
	s.answerChild(ping, "ping", &current) // control: the current child's own request is answered
	if !strings.Contains(current.String(), `"result":{}`) {
		t.Fatalf("ping of the current child not answered: %q", current.String())
	}
}

// The child sends a ping while the relay is blocked writing a large request to its
// full stdin. The relay must keep reading the child's stdout, or both sides wait for each other forever.
func TestChildPingWhileStdinFull(t *testing.T) { stdinFullThenGate(t, true) }

// Control: the same full stdin with a child that does not ping passes even if the relay answers pings on its stdout
// loop. So a failure of TestChildPingWhileStdinFull comes from that answer, not from the test's gate or the large write.
func TestStdinFullNoPingControl(t *testing.T) { stdinFullThenGate(t, false) }

func stdinFullThenGate(t *testing.T, ping bool) {
	gate := filepath.Join(t.TempDir(), "gate")
	def := fakeDef(t)
	def.Env["RELAY_FAKE_GATE"] = gate
	s, base := newTestServerDef(t, def)
	a := newSession(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	// Before ts.Close: killing the child is the only way out of a write blocked on its stdin.
	t.Cleanup(func() { cancel(); s.stop() })
	call := func(body, want string) chan error {
		ch := make(chan error, 1)
		go func() {
			req := newPost(ctx, base, body)
			req.Header.Set("Mcp-Session-Id", a)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				ch <- err
				return
			}
			b, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err == nil && !strings.Contains(string(b), want) {
				err = fmt.Errorf("reply without %s: %.200s", want, b)
			}
			ch <- err
		}()
		return ch
	}
	big := strings.Repeat("y", 1<<20)
	gated := call(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"gated","params":{"ping":%v}}`, ping), `"pad"`)
	waitStatus(t, s, "gated forwarded", func(st serverStatus) bool { return st.InFlight == 1 })
	echo := call(`{"jsonrpc":"2.0","id":2,"method":"echo","params":{"value":"`+big+`"}}`, big[:64])
	waitStatus(t, s, "echo forwarded", func(st serverStatus) bool { return st.InFlight == 2 })
	time.Sleep(200 * time.Millisecond) // the 1 MB write is now blocked on the child's full stdin
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(10 * time.Second)
	for name, ch := range map[string]chan error{"gated": gated, "echo": echo} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-timeout:
			t.Fatalf("%s: no reply within 10 s, relay and child blocked on each other (%+v)", name, s.status())
		}
	}
}

// The text of a failure: the JSON-RPC message, else the first text item of an isError result; nothing past
// maxErrorScan, whose decoding would hold up the other replies of the child.
func TestErrorMessage(t *testing.T) {
	big := json.RawMessage(`{"message":"denied","data":"` + strings.Repeat("x", maxErrorScan) + `"}`)
	for i, c := range []struct {
		m    msg
		want string
	}{
		{msg{"error": json.RawMessage(`{"code":-32602,"message":"Invalid column name 'doctype'"}`)}, "Invalid column name 'doctype'"},
		{msg{"result": json.RawMessage(`{"isError":true,"content":[{"type":"image","data":"AA=="},{"type":"text","text":"timeout"}]}`)}, "timeout"},
		{msg{"result": json.RawMessage(`{"isError":true,"content":[]}`)}, ""},
		{msg{"error": big}, ""},
	} {
		if got := errorMessage(c.m); got != c.want {
			t.Errorf("case %d: %q, want %q", i, got, c.want)
		}
	}
}
