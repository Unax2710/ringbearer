package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Lot 1 review leftover (a): the answer to a request of a child that died meanwhile must not reach the restarted child,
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

// Lot 1 review leftover (b): removing a server from the config closes its open streams (Streamable HTTP GET, legacy
// SSE, 2026-07-28 listen), so their clients reconnect and get 404 instead of staying attached to the removed server.
func TestRemoveClosesStreams(t *testing.T) {
	s, base := newTestServer(t)
	a := newSession(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // before ts.Close, which waits for the open streams
	open := func(what string, req *http.Request) chan struct{} {
		t.Helper()
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %v %v", what, err, resp)
		}
		ended := make(chan struct{})
		go func() {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			close(ended)
		}()
		return ended
	}
	get, _ := http.NewRequestWithContext(ctx, "GET", base+"/servers/fake/mcp", nil)
	get.Header.Set("Mcp-Session-Id", a)
	sse, _ := http.NewRequestWithContext(ctx, "GET", base+"/servers/fake/sse", nil)
	listen := newModernPost(ctx, base, modernBody(`"sub-1"`, "subscriptions/listen", `"notifications":{"toolsListChanged":true}`))
	streams := map[string]chan struct{}{"Streamable HTTP GET": open("GET", get), "legacy SSE": open("SSE", sse), "listen": open("listen", listen)}

	s.remove()
	timeout := time.After(5 * time.Second)
	for what, ended := range streams {
		select {
		case <-ended:
		case <-timeout:
			t.Fatalf("%s stream of a removed server still open 5 s later", what)
		}
	}
}

// Lot 1 review leftover (c): a second GET on the same Streamable HTTP session must not take the first one's
// notifications away: it is refused with 409, and the first stream keeps receiving.
func TestSecondGetStreamRefused(t *testing.T) {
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
	events := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(first.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				events <- d
			}
		}
	}()
	second := get()
	second.Body.Close()
	if second.StatusCode != http.StatusConflict {
		t.Fatalf("second GET on the same session: 409 expected, got %d", second.StatusCode)
	}

	post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"notify"}`)
	for timeout := time.After(5 * time.Second); ; {
		select {
		case e := <-events:
			if strings.Contains(e, "notifications/tools/list_changed") {
				return
			}
		case <-timeout:
			t.Fatal("the first GET stream no longer receives the session's notifications")
		}
	}
}
