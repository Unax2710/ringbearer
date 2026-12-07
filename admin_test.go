package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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

// status() shows the child's CPU time since the previous sample as a percentage of all CPUs, and starts over for
// a new child instead of comparing its CPU time with the previous child's.
func TestStatusCPUPercent(t *testing.T) {
	s, _ := newTestServer(t)
	waitPid(t, s, 0)
	s.mu.Lock()
	j := s.job
	s.mu.Unlock()

	// The last sample, 50%, belongs to the previous child: from before this child started, or with more CPU time
	// than this one has. Under 1 s into this child there is no figure of its own yet: 0, not the stale 50.
	newChild := func(why string, lastCPU, sampledAt time.Duration) {
		t.Helper()
		started := time.Now()
		s.mu.Lock()
		s.startedAt = started
		s.lastCPU, s.lastSample, s.cpuPct = lastCPU, started.Add(sampledAt), 50
		s.mu.Unlock()
		st := s.status()
		// Past 1 s (a stalled runner) the child has a figure of its own, small but not 0: only 50 is wrong then.
		if st.CPU == 50 || st.CPU != 0 && time.Since(started) < time.Second {
			t.Errorf("new child, last sample %s: CPU %v%%, want 0", why, st.CPU)
		}
	}
	newChild("taken before its start", 0, -time.Millisecond)
	newChild("with more CPU time than it has", time.Hour, time.Millisecond)

	// Same child, last sample 1 s ago and 5 s of CPU time less than now. The idle fake child adds little, but
	// the bounds take whatever it adds, and the time status() itself takes.
	_, c1 := j.usage()
	prevCPU := c1 - 5*time.Second
	s.mu.Lock()
	s.startedAt = time.Now().Add(-time.Minute)
	set := time.Now()
	s.lastCPU, s.lastSample = prevCPU, set.Add(-time.Second)
	s.mu.Unlock()
	st := s.status()
	elMax := time.Since(set) + time.Second
	_, c2 := j.usage()
	n := float64(runtime.NumCPU())
	lo := 100*(c1-prevCPU).Seconds()/elMax.Seconds()/n - 0.1 // round1
	hi := 100*(c2-prevCPU).Seconds()/n + 0.1
	if st.CPU < lo || st.CPU > hi {
		t.Fatalf("5 s of CPU time in 1 s on %d CPUs: CPU %v%%, want between %.1f and %.1f", runtime.NumCPU(), st.CPU, lo, hi)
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

// Clearing the history needs X-Ringbearer like every admin POST, and removes the day files.
func TestHistoryClearEndpoint(t *testing.T) {
	dir, _ := historyTo(t)
	ts := httptest.NewServer(newMux(&registry{}, newGuard(defaultAddr, nil, "")))
	t.Cleanup(ts.Close)
	activity.event("", "relay start", "test")
	days := func() []string {
		f, _ := filepath.Glob(filepath.Join(dir, "calls-*.jsonl"))
		return f
	}
	for deadline := time.Now().Add(5 * time.Second); len(days()) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no day file after an event")
		}
	}
	wipe := func(withHeader bool) (int, map[string]any) {
		req, _ := http.NewRequest("POST", ts.URL+"/admin/history/clear", nil)
		if withHeader {
			req.Header.Set("X-Ringbearer", "1")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}
	if code, _ := wipe(false); code != http.StatusForbidden {
		t.Fatalf("without X-Ringbearer: %d", code)
	}
	code, body := wipe(true)
	if code != http.StatusOK {
		t.Fatalf("with X-Ringbearer: %d", code)
	}
	if _, ok := body["seq"]; !ok {
		t.Fatalf("no seq in the clear answer: %v", body)
	}
	// Only the known tool lists may be written again after a clear.
	for _, f := range days() {
		b, _ := os.ReadFile(f)
		for _, l := range strings.Split(string(b), "\n") {
			var e eventRecord
			if json.Unmarshal([]byte(l), &e) == nil && e.Event != "" && e.Event != "tools" {
				t.Fatalf("%s kept after a clear: %s", filepath.Base(f), l)
			}
		}
	}
}

// The dashboard footer shows the relay's version: /admin/status reports the build's version variable.
func TestStatusReportsVersion(t *testing.T) {
	old := version
	version = "1.2.3-test"
	defer func() { version = old }()
	base := guardedRelay(t, newGuard(defaultAddr, nil, ""))
	var st struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(expect(t, base, adminStatus, http.StatusOK)), &st); err != nil {
		t.Fatal(err)
	}
	if st.Version != "1.2.3-test" {
		t.Errorf("status version %q, want 1.2.3-test", st.Version)
	}
}

// The dashboard shows how many sessions each client has open: /admin/status counts them per clientInfo name.
func TestStatusCountsSessionsPerClient(t *testing.T) {
	s, base := newTestServer(t)
	newSession(t, base)
	newSession(t, base)
	if got := s.status().Clients["test"].Sessions; got != 2 {
		t.Errorf("two sessions of client test: %d", got)
	}
	var st struct {
		Servers []struct {
			Clients map[string]struct {
				Sessions int `json:"sessions"`
			} `json:"clients"`
		} `json:"servers"`
	}
	resp, err := http.Get(base + "/admin/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil || len(st.Servers) != 1 || st.Servers[0].Clients["test"].Sessions != 2 {
		t.Errorf("status JSON: %+v (%v)", st, err)
	}
}

// An empty env or args (as the dashboard saves them: dropped) is the same child as the hand-written "env": {}.
func TestSameChildEmptyEnvAndArgs(t *testing.T) {
	written := serverDef{Command: "x", Args: []string{}, Env: map[string]string{}}
	if !sameChild(written, serverDef{Command: "x"}) {
		t.Error(`"env": {} and "args": [] against none: a different child`)
	}
	if sameChild(written, serverDef{Command: "x", Env: map[string]string{"K": "v"}}) {
		t.Error("a new env variable: the same child")
	}
	if sameChild(written, serverDef{Command: "x", Args: []string{"a"}}) {
		t.Error("a new argument: the same child")
	}
}
