package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// B5 (audit 2026-11-30): a Streamable HTTP client that asks for a known legacy version must get it back, not the
// child's. An unknown version still gets the child's (the fake child answers 2025-06-18).
func TestStreamableEchoesProtocolVersion(t *testing.T) {
	base := newTestRelay(t)
	for asked, want := range map[string]string{"2025-03-26": "2025-03-26", "2024-11-05": "2024-11-05", "2099-01-01": "2025-06-18"} {
		msgs, sess := post(t, base, "", strings.Replace(initBody, `"protocolVersion":"2025-06-18"`, `"protocolVersion":"`+asked+`"`, 1))
		var r struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if sess == "" || len(msgs) != 1 || json.Unmarshal(msgs[0]["result"], &r) != nil {
			t.Fatalf("initialize %s: session %q, reply %v", asked, sess, msgs)
		}
		if r.ProtocolVersion != want {
			t.Fatalf("asked %s, got protocolVersion %q, want %q", asked, r.ProtocolVersion, want)
		}
	}
}
