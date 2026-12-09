package main

import (
	"crypto/rand"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// spilledPath is the file a spilled text names in its last line.
func spilledPath(t *testing.T, text string) string {
	t.Helper()
	_, rest, ok := strings.Cut(text, "The whole response is in the file ")
	path, _, ok2 := strings.Cut(rest, ": read it there")
	if !ok || !ok2 {
		t.Fatalf("no path in %q", text)
	}
	return path
}

// spill, after the other rules: a text over spillBytes from a read-only tool, for a local client, without
// structuredContent. on writes it whole to a 0600 file and sends its start, cut on a whole character, and the path;
// observe writes nothing and counts what the client would have got. Anything else is delivered byte for byte.
func TestSpill(t *testing.T) {
	logs := t.TempDir()
	dir := filepath.Join(logs, "spill")
	newSpill := func(opt optimizeDef, logs string) *server {
		s := newServer("t", serverDef{Optimize: opt, SpillBytes: 3000}, io.Discard)
		s.readOnly = map[string]bool{"ro": true}
		s.logPath = filepath.Join(logs, "t.log")
		return s
	}
	resp := func(text, extra string) []byte {
		return toolResponse(`{"content":[{"type":"text","text":` + string(mustJSON(text)) + `}]` + extra + `}`)
	}
	// 3-byte characters: byte 2000 falls inside one, the start ends at 1998.
	big := strings.Repeat("€", 1001)

	// Observe, the default: nothing written, the client gets the response as it was.
	data := resp(big, "")
	out, counts := newSpill(optimizeDef{}, logs).optimize(data, "ro", true)
	if string(out) != string(data) || len(counts) != 1 || counts[0].Rule != "spill" || counts[0].Applied || counts[0].Before != len(big) {
		t.Fatalf("observe: %+v", counts)
	}
	observedAfter := counts[0].After
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("observe wrote the spill folder: %v", err)
	}

	// On: a spilled file older than spillKeep goes on the write; any other file and the logs next to it stay.
	os.Mkdir(dir, 0o700)
	old, foreign := filepath.Join(dir, rand.Text()+".txt"), filepath.Join(dir, "notes.txt")
	past := time.Now().Add(-spillKeep - time.Hour)
	for _, p := range []string{old, foreign, filepath.Join(logs, "relay.log")} {
		os.WriteFile(p, []byte("x"), 0o600)
		os.Chtimes(p, past, past)
	}
	spillPurged.Store(0) // no purge in the last hour, whatever ran before
	out, counts = newSpill(optimizeDef{Spill: "on"}, logs).optimize(data, "ro", true)
	got := texts(t, out)[0]
	if !strings.HasPrefix(got, big[:1998]+"\n\n[ringbearer: response cut after 1998 of its 3003 bytes.") || !utf8.ValidString(got) {
		t.Fatalf("on: %q", got)
	}
	if want := []optCount{{"spill", true, len(big), len(got)}}; !slices.Equal(counts, want) || len(got) != observedAfter {
		t.Errorf("on: counts %+v, want %+v (observed after %d)", counts, want, observedAfter)
	}
	path := spilledPath(t, got)
	if !filepath.IsAbs(path) || filepath.Dir(path) != dir {
		t.Errorf("spill file %s, not in %s", path, dir)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != big {
		t.Errorf("spill file: %v, %d bytes", err, len(b))
	}
	if fi, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("spill file mode: %v %v", fi, err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old spill file kept: %v", err)
	}
	for _, p := range []string{foreign, filepath.Join(logs, "relay.log")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("purge removed %s: %v", p, err)
		}
	}

	// The limit is per text item: two over it, two files. Within the hour, these writes do not purge.
	old = filepath.Join(dir, rand.Text()+".txt")
	os.WriteFile(old, []byte("x"), 0o600)
	os.Chtimes(old, past, past)
	big2 := strings.Repeat("y", 3500)
	two := toolResponse(`{"content":[{"type":"text","text":` + string(mustJSON(big)) + `},{"type":"text","text":"` + big2 + `"}]}`)
	out, counts = newSpill(optimizeDef{Spill: "on"}, logs).optimize(two, "ro", true)
	got2 := texts(t, out)
	if want := []optCount{{"spill", true, len(big) + len(big2), len(got2[0]) + len(got2[1])}}; !slices.Equal(counts, want) {
		t.Errorf("two items: counts %+v, want %+v", counts, want)
	}
	for i, want := range []string{big, big2} {
		if b, err := os.ReadFile(spilledPath(t, got2[i])); err != nil || string(b) != want {
			t.Errorf("two items, file %d: %v, %d bytes", i, err, len(b))
		}
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("purged again within the hour: %v", err)
	}

	// The text as the client would get it: compact on brings this one under the limit, compact in observe does not.
	pretty := "[\n" + strings.Repeat("    1,\n", 600) + "    1\n]"
	data = resp(pretty, "")
	if _, counts = newSpill(optimizeDef{Compact: "on"}, logs).optimize(data, "ro", true); slices.ContainsFunc(counts, func(c optCount) bool { return c.Rule == "spill" }) {
		t.Errorf("compact on: spill counted %+v", counts)
	}
	if _, counts = newSpill(optimizeDef{}, logs).optimize(data, "ro", true); !slices.ContainsFunc(counts, func(c optCount) bool { return c.Rule == "spill" && c.Before == len(pretty) }) {
		t.Errorf("compact observed: %+v", counts)
	}

	// Nothing spilled, nothing counted.
	notAFolder := t.TempDir()
	os.WriteFile(filepath.Join(notAFolder, "spill"), nil, 0o600) // the folder cannot be created
	for _, c := range []struct {
		name  string
		s     *server
		data  []byte
		tool  string
		local bool
	}{
		{"at the limit", newSpill(optimizeDef{Spill: "on"}, logs), resp(strings.Repeat("€", 1000), ""), "ro", true},
		{"not read-only", newSpill(optimizeDef{Spill: "on"}, logs), resp(big, ""), "rw", true},
		{"structuredContent", newSpill(optimizeDef{Spill: "on"}, logs), resp(big, `,"structuredContent":{"a":1}`), "ro", true},
		{"not a local client", newSpill(optimizeDef{Spill: "on"}, logs), resp(big, ""), "ro", false},
		{"off", newSpill(optimizeDef{Spill: "off"}, logs), resp(big, ""), "ro", true},
		{"write failed", newSpill(optimizeDef{Spill: "on"}, notAFolder), resp(big, ""), "ro", true},
	} {
		if out, counts := c.s.optimize(c.data, c.tool, c.local); string(out) != string(c.data) || counts != nil {
			t.Errorf("%s: %+v %s", c.name, counts, out)
		}
	}
	// Just over the minimum threshold, the start and the line would make it longer.
	s := newSpill(optimizeDef{Spill: "on"}, logs)
	s.def.SpillBytes = minSpillBytes
	if data := resp(strings.Repeat("x", minSpillBytes+1), ""); !slices.Equal(texts(t, mustOpt(s, data)), texts(t, data)) {
		t.Errorf("a text the spill would lengthen was changed")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 5 {
		t.Errorf("spill folder: %d files, want the 3 written, notes.txt and the old one kept within the hour", len(entries))
	}
}

func mustOpt(s *server, data []byte) []byte {
	out, _ := s.optimize(data, "ro", true)
	return out
}

// Through the relay: a local client gets the start and the path, the activity records the spill.
func TestSpillThroughRelay(t *testing.T) {
	def := fakeDef(t)
	def.Env["RELAY_FAKE_RAW"] = "1"
	def.Optimize = optimizeDef{Spill: "on"}
	s, base := newTestServerDef(t, def)
	logs := t.TempDir()
	s.mu.Lock()
	s.logPath = filepath.Join(logs, "fake.log")
	s.mu.Unlock()
	sess := newSession(t, base)
	post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	big := strings.Repeat("ab", 12500)
	body := mustJSON(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "raw",
		"arguments": map[string]any{"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": big}}}}}})
	msgs, _ := post(t, base, sess, string(body))
	if len(msgs) != 1 {
		t.Fatalf("tools/call: %v", msgs)
	}
	got := texts(t, mustJSON(msgs[0]))[0]
	if !strings.HasPrefix(got, big[:spillHead]+"\n\n[ringbearer:") {
		t.Fatalf("delivered: %q", got)
	}
	if b, err := os.ReadFile(spilledPath(t, got)); err != nil || string(b) != big {
		t.Errorf("spill file: %v, %d bytes", err, len(b))
	}
	calls, _ := activity.since(0)
	if !slices.ContainsFunc(calls, func(c callRecord) bool {
		return c.Name == "raw" && slices.Equal(c.Opt, []optCount{{"spill", true, len(big), len(got)}})
	}) {
		t.Errorf("no spill in the activity")
	}
}

// Local: over loopback, to a loopback name, with no proxy header.
func TestLocalClient(t *testing.T) {
	for _, c := range []struct {
		remote, host, header string
		want                 bool
	}{
		{"127.0.0.1:5000", "127.0.0.1:8802", "", true},
		{"[::1]:5000", "localhost:8802", "", true},
		{"192.0.2.1:5000", "127.0.0.1:8802", "", false},
		{"127.0.0.1:5000", "relay.example.com", "", false},
		{"127.0.0.1:5000", "127.0.0.1:8802", "X-Forwarded-For", false},
		{"127.0.0.1:5000", "127.0.0.1:8802", "Forwarded", false},
		{"127.0.0.1:5000", "127.0.0.1:8802", "X-Forwarded-Host", false},
		{"127.0.0.1:5000", "127.0.0.1:8802", "X-Real-IP", false},
		{"127.0.0.1:5000", "localhost", "Via", false},
		{"127.0.0.1:5000", "localhost", "CF-Connecting-IP", false},
		{"127.0.0.1:5000", "[::1]", "True-Client-IP", false},
		{"127.0.0.1:5000", "[::1]", "", true},
	} {
		r := httptest.NewRequest("POST", "http://"+c.host+"/servers/x/mcp", nil)
		r.RemoteAddr = c.remote
		if c.header != "" {
			r.Header.Set(c.header, "for=192.0.2.1")
		}
		if got := localClient(r); got != c.want {
			t.Errorf("%s to %s %s: %v", c.remote, c.host, c.header, got)
		}
	}
}
