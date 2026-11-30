package main

import (
	"strings"
	"testing"
)

// B8 (2026-11-30 audit): a sleeping server whose command now runs another MCP server must not announce the old one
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
