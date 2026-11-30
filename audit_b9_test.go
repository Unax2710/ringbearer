package main

import (
	"os"
	"path/filepath"
	"testing"
)

// B9 (audit 2026-11-30): an entry without a command (a Claude Desktop "url" entry copied by hand) has nothing to run.
// It must be skipped at load, like the other invalid entries, instead of being restarted forever.
func TestReadConfigRejectsMissingCommand(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "relay.json")
	os.WriteFile(cfg, []byte(`{"mcpServers":{"web":{"url":"https://example.com/mcp"},"blank":{"command":"  "},"ok":{"command":"x"}}}`), 0o644)
	defs, invalid, _, err := readConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := defs["ok"]; !ok || len(defs) != 1 || !invalid["web"] || !invalid["blank"] {
		t.Fatalf("entries without a command must be invalid: defs %v, invalid %v", defs, invalid)
	}
}
