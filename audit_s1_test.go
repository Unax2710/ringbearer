//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// S1 (audit 2026-11-30): relay.json may hold secrets in env, and the logs hold the servers' stderr. What ringbearer
// creates must be readable by its user only: files 0600, folders 0700.
func TestCreatedFilesArePrivate(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "cfg", "relay.json")
	if err := ensureConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	if err := writePID(dir); err != nil {
		t.Fatal(err)
	}
	lf := newRotatingFile(filepath.Join(dir, "x.log"))
	if _, err := lf.Write([]byte("line\n")); err != nil {
		t.Fatal(err)
	}
	lf.Close()
	for _, c := range []struct {
		path string
		want os.FileMode
	}{
		{filepath.Dir(cfg), 0o700 | os.ModeDir},
		{cfg, 0o600},
		{pidFile(dir), 0o600},
		{filepath.Join(dir, "x.log"), 0o600},
	} {
		st, err := os.Stat(c.path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode() != c.want {
			t.Errorf("%s: mode %v, want %v", c.path, st.Mode(), c.want)
		}
	}
}
