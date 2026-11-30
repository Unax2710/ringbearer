//go:build linux || darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// B7 (2026-11-30 audit): two reloads at once (watch tick and dashboard PUT) must leave the registry on the newest file.
// The config is a FIFO so the first reload stays inside its read, after its os.Stat, while the file
// is saved again and a second reload runs: the slow one must not apply its older snapshot last.
func TestConcurrentReloadsKeepNewestConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "relay.json")
	exe, _ := os.Executable()
	fake := fmt.Sprintf(`{"command":%q,"env":{"RELAY_FAKE_CHILD":"1"}}`, exe)
	v1 := `{"mcpServers":{"a":` + fake + `}}`
	v2 := `{"mcpServers":{"a":` + fake + `,"c":` + fake + `}}`
	if err := os.WriteFile(cfg, []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := &registry{cfgPath: cfg, logDir: t.TempDir(), servers: map[string]*server{}}
	if err := reg.apply(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, s := range reg.list() {
			s.stop()
		}
	})

	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	opened, release := make(chan error, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	go func() {
		f, err := os.OpenFile(cfg, os.O_WRONLY, 0) // returns once the first reload opens it for reading
		opened <- err
		if err != nil {
			return
		}
		<-release
		f.WriteString(v1)
		f.Close()
	}()
	first := make(chan error, 1)
	go func() { first <- reg.apply() }()
	select {
	case err := <-opened:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first reload never opened the config")
	}

	// Saved again meanwhile (v2 adds c), and a second reload.
	if err := os.WriteFile(cfg+".new", []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cfg+".new", cfg); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() { second <- reg.apply() }()
	select {
	case err := <-second: // main: done at once, the first reload holds no lock while it reads
		second <- err
	case <-time.After(time.Second): // a fix may make it wait for the first
	}
	unblock() // the first reload now reads v1
	timeout := time.After(5 * time.Second)
	for name, ch := range map[string]chan error{"first": first, "second": second} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s reload: %v", name, err)
			}
		case <-timeout:
			t.Fatalf("%s reload never finished", name)
		}
	}
	if reg.get("c") == nil {
		t.Fatal("the file on disk has c (v2) but the registry ended on v1: the slower reload applied its older snapshot last")
	}
}
