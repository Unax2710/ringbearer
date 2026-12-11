package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// toolResult is the answer to a tools/call that failed as a tool: a result with isError and the text, never an error member.
func toolResult(t *testing.T, m rpcMsg) string {
	t.Helper()
	var r struct {
		IsError bool
		Content []struct{ Text string }
	}
	if m["error"] != nil || json.Unmarshal(m["result"], &r) != nil || !r.IsError || len(r.Content) != 1 {
		t.Fatalf("an isError result expected, got %v", m)
	}
	return r.Content[0].Text
}

// A tools/call that waits longer than callTimeout gets an isError result naming the server and the delay, the child is
// told to cancel it, and the server keeps working for the next call.
func TestCallTimeout(t *testing.T) {
	def := fakeDef(t)
	def.CallTimeout = "1s"
	s, base := newTestServerDef(t, def)
	a := newSession(t, base)

	msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":30}}}`)
	if len(msgs) != 1 || string(msgs[0]["id"]) != "1" {
		t.Fatalf("one reply with id 1 expected, got %v", msgs)
	}
	if text := toolResult(t, msgs[0]); !strings.Contains(text, "server fake: no response within 1s (callTimeout)") {
		t.Fatalf("text: %q", text)
	}
	if s.status().Errors != 1 {
		t.Fatalf("the timeout must count as an error: %+v", s.status())
	}
	if st := childState(t, base, a); st.Cancelled != 1 {
		t.Fatalf("the child must be told to cancel: %+v", st)
	}
	msgs, _ = post(t, base, a, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":0}}}`)
	if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "finished") || strings.Contains(string(msgs[0]["result"]), "isError\":true") {
		t.Fatalf("the next call must work: %v", msgs)
	}
}

// A call that answers in time is untouched, and a method other than tools/call is never cut short.
func TestCallTimeoutLeavesOthers(t *testing.T) {
	def := fakeDef(t)
	def.CallTimeout = "1s"
	_, base := newTestServerDef(t, def)
	a := newSession(t, base)
	msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"echo","params":{"value":"slow","ms":1500}}`)
	if len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "slow") {
		t.Fatalf("echo longer than callTimeout: %v", msgs)
	}
}

// A server that stops while a tools/call runs, or is stopped when it arrives, answers isError too; other methods keep
// their JSON-RPC error.
func TestToolCallFailuresAreResults(t *testing.T) {
	_, base := newTestServer(t)
	a := newSession(t, base)
	admin := func(action string) {
		req, _ := http.NewRequest("POST", base+"/admin/servers/fake/"+action, nil)
		req.Header.Set("X-Ringbearer", "1")
		http.DefaultClient.Do(req)
	}
	admin("stop")
	msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":0}}}`)
	if len(msgs) != 1 || !strings.Contains(toolResult(t, msgs[0]), "stopped (maintenance)") {
		t.Fatalf("tools/call on a stopped server: %v", msgs)
	}
	msgs, _ = post(t, base, a, `{"jsonrpc":"2.0","id":2,"method":"state"}`)
	if len(msgs) != 1 || !strings.Contains(string(msgs[0]["error"]), "maintenance") {
		t.Fatalf("another method keeps its error: %v", msgs)
	}
}

// callTimeout is "0" (no limit) or at least one second; it never restarts the child.
func TestCallTimeoutConfig(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "0": true, "10m": true, "1s": true, "500ms": false, "-1m": false, "soon": false} {
		if err := checkDef("x", serverDef{Command: "c", CallTimeout: v}); (err == nil) != ok {
			t.Errorf("callTimeout %q: error %v, valid expected %v", v, err, ok)
		}
	}
	if !sameChild(serverDef{Command: "c"}, serverDef{Command: "c", CallTimeout: "10m"}) {
		t.Error("callTimeout changed the child")
	}
	if got := (serverDef{}).callTimeout(); got.String() != "6m0s" {
		t.Errorf("default: %v", got)
	}
	if got := (serverDef{CallTimeout: "0"}).callTimeout(); got != 0 {
		t.Errorf("0: %v", got)
	}
}
