package main

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"
)

// B3 (audit 2026-11-30): an unused Streamable HTTP session expires and its client gets 404;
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
