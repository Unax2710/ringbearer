package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// A server whose env sets PATH (an entry imported from Claude Desktop) must find its command
// in that PATH, not only in the relay's. On Windows the key may be spelled Path and the command lacks its .exe.
func TestCommandFoundInEnvPath(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name, file, key := "rb-envpath-child", "rb-envpath-child", "PATH"
	if runtime.GOOS == "windows" {
		file, key = name+".exe", "Path"
	}
	want := filepath.Join(dir, file)
	if err := os.WriteFile(want, data, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd, err := buildCmd(serverDef{Command: name, Env: map[string]string{key: dir}})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Err != nil || !strings.EqualFold(cmd.Path, want) {
		t.Fatalf("%s only in env %s=%s: want %s, got path %q (%v)", name, key, dir, want, cmd.Path, cmd.Err)
	}
}

// An idle-stop server that keeps failing at the maximum backoff, with no request for over a minute, goes back to
// sleep instead of restarting for nobody.
func TestSuperviseGivesUpWithNoClient(t *testing.T) {
	s := newServer("broken", serverDef{Command: filepath.Join(t.TempDir(), "missing"), IdleTimeout: "1s"}, io.Discard)
	// The first failure is already at the cap.
	s.maxBackoff = time.Second
	// Woken as by a request, whose client has given up since.
	s.start()
	s.mu.Lock()
	s.lastUsed = time.Now().Add(-2 * time.Minute)
	s.mu.Unlock()
	go s.supervise()
	t.Cleanup(s.remove)

	// A supervisor that keeps trying stays "restarting" between attempts: only asleep makes it "idle" again.
	waitStatus(t, s, "back to idle after the failure", func(st serverStatus) bool { return st.Restarts >= 1 && st.State == "idle" })
}

// A stop or a removal that came while the child was starting (s.kill still nil, so they could not reach it): runChild
// kills the child itself, and the exit does not count as a crash.
func TestRunChildAbortsForStoppedServer(t *testing.T) {
	for _, why := range []string{"stopped", "removed"} {
		t.Run(why, func(t *testing.T) {
			s := newServer("fake", fakeDef(t), io.Discard)
			if why == "stopped" {
				s.stopped = true
			} else {
				s.removed = true
			}
			done := make(chan struct{})
			go func() { s.runChild(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				s.mu.Lock()
				kill := s.kill
				s.mu.Unlock()
				if kill != nil {
					kill()
				}
				<-done
				t.Fatal("the child of a server stopped during its start kept running")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.manual {
				t.Fatal("the aborted child's exit was counted as a crash")
			}
		})
	}
}

// shortHung shortens the hung-child thresholds for the servers the test creates next.
func shortHung(t *testing.T, after, wait time.Duration) {
	oldAfter, oldWait := hungAfter, pingTimeout
	hungAfter, pingTimeout = after, wait
	t.Cleanup(func() { hungAfter, pingTimeout = oldAfter, oldWait })
}

// A frozen child (alive, no longer reading its stdin) holding a request gets no answer to its ping: the relay kills
// it, records a hung event, and the supervisor restarts it.
func TestFrozenChildRestarted(t *testing.T) {
	dir, _ := historyTo(t)
	shortHung(t, 500*time.Millisecond, 500*time.Millisecond)
	def := fakeDef(t)
	def.Env["RELAY_FAKE_GATE"] = filepath.Join(t.TempDir(), "never") // gated never reads its stdin again
	s, base := newTestServerDef(t, def)
	a := newSession(t, base)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req := newPost(ctx, base, `{"jsonrpc":"2.0","id":1,"method":"gated","params":{"ping":false}}`)
	req.Header.Set("Mcp-Session-Id", a)
	if msgs, _ := send(t, req); len(msgs) != 1 || !strings.Contains(string(msgs[0]["error"]), "stopped during the request") {
		t.Fatalf("frozen child: %v", msgs)
	}
	waitStatus(t, s, "restart after the freeze", func(st serverStatus) bool { return st.Restarts == 1 && st.State == "ready" })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		events, _ := historyEvents(t, dir, "fake")
		if slices.ContainsFunc(events, func(e eventRecord) bool { return e.Event == "hung" }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no hung event in the history: %+v", events)
		}
	}
}

// A slow child answers the relay's ping and is left alone; with no request waiting it is not pinged at all.
func TestSlowChildNotRestarted(t *testing.T) {
	shortHung(t, 500*time.Millisecond, 10*time.Second) // the default answer time: a loaded runner still makes it
	s, base := newTestServer(t)
	a := newSession(t, base)
	if msgs, _ := post(t, base, a, `{"jsonrpc":"2.0","id":1,"method":"echo","params":{"value":"slow","ms":2000}}`); len(msgs) != 1 || !strings.Contains(string(msgs[0]["result"]), "slow") {
		t.Fatalf("slow echo: %v", msgs)
	}
	time.Sleep(time.Second) // a ping decided just before the echo's reply has reached the child
	pings := childState(t, base, a).Pings
	if restarts := s.status().Restarts; pings == 0 || restarts != 0 {
		t.Fatalf("slow child: %d ping(s), %d restart(s); want pings and no restart", pings, restarts)
	}
	time.Sleep(2 * time.Second)
	if n := childState(t, base, a).Pings; n != pings {
		t.Fatalf("pinged with no request waiting: %d ping(s), then %d", pings, n)
	}
}
