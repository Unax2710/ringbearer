package main

import (
	"os"
	"path/filepath"
	"testing"
)

// B11 (audit 2026-11-30): a name with '/' or '\', or "." / "..", sends <name>.log outside the logs folder or into a
// missing one, and the server's stderr is lost. Such names are refused at load. Other hand-written names (a space)
// keep working: clients escape them in the URL.
func TestReadConfigRejectsPathNames(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "relay.json")
	os.WriteFile(cfg, []byte(`{"mcpServers":{"org/srv":{"command":"x"},"a\\b":{"command":"x"},"..":{"command":"x"},
		"../x":{"command":"x"},"Watch":{"command":"x"},"my server":{"command":"x"},"ok":{"command":"x"}}}`), 0o644)
	defs, invalid, _, err := readConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, space := defs["my server"]
	_, ok := defs["ok"]
	if !space || !ok || len(defs) != 2 || !invalid["org/srv"] || !invalid[`a\b`] || !invalid[".."] || !invalid["../x"] || !invalid["Watch"] {
		t.Fatalf("names with a path separator or dots must be invalid, others kept: defs %v, invalid %v", defs, invalid)
	}
}
