package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A child answers its first initialize with "result": null, then a legacy SSE client (2024-11-05) initializes.
// Rewriting that result's protocolVersion in the SSE goroutine must not panic on it, which brings the whole relay down.
// The null result must be refused like a failed start: the restarted child answers the client, with its version.
func TestLegacyInitNullResult(t *testing.T) {
	def := fakeDef(t)
	def.Env["RELAY_FAKE_INIT_NULL"] = filepath.Join(t.TempDir(), "init-null")
	s, base := newTestServerDef(t, def)
	c := openSSE(t, base)
	if code := postTo(t, c.endpoint, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"old","version":"1"}}}`); code != http.StatusAccepted {
		t.Fatalf("initialize: HTTP %d", code)
	}
	waitStatus(t, s, "null initialize result refused", func(st serverStatus) bool { return st.Restarts >= 1 })
	if code := postTo(t, c.endpoint, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != http.StatusAccepted {
		t.Fatalf("ping: HTTP %d", code)
	}
	gotInit, gotPing := false, false
	timeout := time.After(10 * time.Second) // the restart comes after a 1 s backoff
	for !gotInit || !gotPing {
		select {
		case e, ok := <-c.events:
			if !ok {
				t.Fatal("SSE stream closed")
			}
			var m rpcMsg
			json.Unmarshal([]byte(e[1]), &m)
			switch string(m["id"]) {
			case "0":
				if !strings.Contains(string(m["result"]), `"protocolVersion":"2024-11-05"`) {
					t.Fatalf("initialize reply: %s", e[1])
				}
				gotInit = true
			case "1":
				gotPing = true
			}
		case <-timeout:
			t.Fatalf("initialize reply %v, ping reply %v within 10 s (%+v)", gotInit, gotPing, s.status())
		}
	}
}
