//go:build linux

package main

import "testing"

func TestLinuxUsage(t *testing.T) {
	_, j, _ := startTree(t)
	if mem, _ := j.usage(); mem == 0 {
		t.Fatal("usage() returned no memory for a running child")
	}
	if relayMemory() == 0 {
		t.Fatal("relayMemory() returned 0")
	}
}
