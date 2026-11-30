package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A sleeping server whose command now runs another MCP server must not announce the old one
// (serverInfo, capabilities, instructions) to new sessions until it wakes up.
func TestNewDefinitionDropsCachedInitialize(t *testing.T) {
	def := fakeDef(t)
	def.IdleTimeout = "1s"
	s, base := newTestServerDef(t, def)
	newSession(t, base) // first start: the relay keeps this child's initialize result
	waitStatus(t, s, "idle stop", isIdle)

	other := fakeDef(t)
	other.IdleTimeout = "1s"
	other.Env["RELAY_FAKE_NAME"] = "other"
	if s.setDef(other) { // as registry.apply on a config change
		s.restart()
	}
	msgs, _ := post(t, base, "", initBody)
	if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), `"name":"other"`) {
		t.Fatalf("new session after the command change: serverInfo of the new server expected, got %s", msgs)
	}
}

// Removing a server from the config closes its open streams (Streamable HTTP GET, legacy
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
