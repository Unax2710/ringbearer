package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// R1 (audit 2026-11-30): the child sends a ping while the relay is blocked writing a large request to its
// full stdin. The relay must keep reading the child's stdout, or both sides wait for each other forever.
func TestChildPingWhileStdinFull(t *testing.T) { stdinFullThenGate(t, true) }

// Control for R1: the same full stdin with a child that does not ping passes, even without the fix.
// So the ping answered from the stdout loop is what blocked, not the test's gate or the large write.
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
	r1 := call(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"r1","params":{"ping":%v}}`, ping), `"pad"`)
	waitStatus(t, s, "r1 forwarded", func(st serverStatus) bool { return st.InFlight == 1 })
	echo := call(`{"jsonrpc":"2.0","id":2,"method":"echo","params":{"value":"`+big+`"}}`, big[:64])
	waitStatus(t, s, "echo forwarded", func(st serverStatus) bool { return st.InFlight == 2 })
	time.Sleep(200 * time.Millisecond) // the 1 MB write is now blocked on the child's full stdin
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(10 * time.Second)
	for name, ch := range map[string]chan error{"r1": r1, "echo": echo} {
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
