package main

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"
)

// B2 (audit 2026-11-30): a Streamable HTTP request cancelled by the client, to a child that honors the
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
