package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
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
