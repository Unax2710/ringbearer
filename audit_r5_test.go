package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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

// R5 (2026-11-30 audit): a burst of notifications/message fills a slow client's GET stream; the tools/list_changed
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
