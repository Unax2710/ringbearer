package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A log rolls over to <file>.1 when the next write would take it past maxLogSize, and only one old file is kept.
func TestRotatingFileRollsOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	lf := newRotatingFile(path)
	t.Cleanup(func() { lf.Close() }) // before the TempDir removal: Windows refuses to delete an open file
	size := func(p string) int64 {
		t.Helper()
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	write := func(b []byte) {
		t.Helper()
		if _, err := lf.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	chunk := bytes.Repeat([]byte("x"), maxLogSize/5)
	for range 5 {
		write(chunk)
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) || size(path) != maxLogSize {
		t.Fatalf("exactly maxLogSize written: no rollover expected (.1: %v, size %d)", err, size(path))
	}

	write([]byte("next\n"))
	if size(path+".1") != maxLogSize || size(path) != 5 {
		t.Fatalf("first rollover: .1 has %d bytes, the log %d", size(path+".1"), size(path))
	}

	for range 5 { // the fifth chunk no longer fits: second rollover
		write(chunk)
	}
	old, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(old, []byte("next\n")) || len(old) != 5+4*len(chunk) || size(path) != int64(len(chunk)) {
		t.Fatalf("second rollover: .1 must replace the first one (%d bytes, starts %q), the log %d bytes",
			len(old), old[:min(len(old), 5)], size(path))
	}
}
