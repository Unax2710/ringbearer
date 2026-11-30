package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// B12 (2026-11-30 audit): a server whose env sets PATH (an entry imported from Claude Desktop) must find its command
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
	name, file, key := "rb-b12-child", "rb-b12-child", "PATH"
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
