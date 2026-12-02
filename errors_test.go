package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestErrorKind(t *testing.T) {
	for _, c := range []struct {
		code int
		text string
		want string
	}{
		{0, "", "unknown"},
		{-32000, "", "unknown"},
		{-32000, "server db stopped during the request (not replayed)", "crash"},
		{-32000, "server db unavailable: process stopped", "crash"},
		{-32000, "server db not ready after 60 s", "timeout"},
		{-32001, "MCP error -32001: Request timed out", "timeout"},
		{0, "The operation was canceled.", "cancelled"},
		{0, "Write refused: this connection is read-only", "guard"},
		{-32602, "Invalid column name 'doctype'", "invalid"},
		{0, "Missing required argument: sql", "invalid"},
		{-32602, "rejected", "invalid"},
		{0, "boom", "other"},
	} {
		if got := errorKind(c.code, c.text); got != c.want {
			t.Errorf("errorKind(%d, %q) = %q, want %q", c.code, c.text, got, c.want)
		}
	}
}

func TestNormalizeError(t *testing.T) {
	for _, c := range []struct{ text, want string }{
		{"Invalid column name 'doctype'.", "Invalid column name '…'."},
		{`Table "orders" has no row 42`, "Table '…' has no row <n>"},
		{"can't read id 550e8400-e29b-41d4-a716-446655440000", "can't read id <n>"},
		{"line 3, column 12: unexpected `}`", "line <n>, column <n>: unexpected '…'"},
		{"", ""},
	} {
		if got := normalizeError(c.text); got != c.want {
			t.Errorf("normalizeError(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

// One day of failures by hand: grouping, repeated attempts per session, the calls without a message or without
// argument names, and the calls just outside the range.
func TestErrorsGrouping(t *testing.T) {
	dir := t.TempDir()
	at := func(s string) time.Time { return localTime(t, s) }
	fail := func(when time.Time, session, client, name, text string, ms float64, args []string) callRecord {
		return callRecord{Time: when, Client: client, Server: "db", Method: "tools/call", Name: name, Ms: ms, Status: "tool error",
			ErrorText: text, Session: session, ArgNames: args}
	}
	nine, ten := at("2026-06-10 09:00"), at("2026-06-10 10:00")
	writeDay(t, dir, "2026-06-09", fail(at("2026-06-09 23:00"), "s1", "cc", "run_select", "too early", 0, nil))
	writeDay(t, dir, "2026-06-10",
		fail(nine, "s1", "cc", "run_select", "Invalid column name 'doctype'", 100, []string{"db", "sql"}),
		fail(nine.Add(20*time.Second), "s1", "cc", "run_select", "Invalid column name 'docnum'", 100, []string{"db", "sql"}),
		fail(nine.Add(5*time.Minute), "s1", "cc", "run_select", "Invalid column name 'n'", 100, []string{"sql"}),
		fail(nine.Add(5*time.Minute+10*time.Second), "s2", "codex", "run_select", "Invalid column name 'x'", 100, nil),
		callRecord{Time: ten, Client: "cc", Server: "db", Method: "tools/call", Name: "run_select", Status: "error", Code: -32000, Session: "s1"},
		callRecord{Time: ten.Add(10 * time.Second), Client: "cc", Server: "db", Method: "tools/call", Name: "run_select", Status: "ok", Session: "s1"},
		callRecord{Time: ten.Add(30 * time.Second), Client: "cc", Server: "db", Method: "tools/call", Name: "run_select", Status: "error", Code: -32000, Session: "s1"},
	)
	writeDay(t, dir, "2026-06-11",
		fail(at("2026-06-10 23:59"), "s1", "cc", "late", "boom", 0, []string{}), // started the day before: in the range
		fail(at("2026-06-11 00:30"), "s1", "cc", "late", "boom", 0, nil),
	)
	now := at("2026-06-12 12:00")
	w, err := rangeWindow("2026-06-10", "2026-06-10", now)
	if err != nil {
		t.Fatal(err)
	}
	r := errorsOf(dir, w, "", 60)
	if r.Failed != 7 || r.NoMessage != 2 || r.Repeated != 2 || r.GroupsTotal != 3 || !r.Covered || r.Within != 60 {
		t.Fatalf("failed %d, noMessage %d, repeated %d, groups %d, covered %v, within %d",
			r.Failed, r.NoMessage, r.Repeated, r.GroupsTotal, r.Covered, r.Within)
	}
	var rows []string
	for _, g := range r.Groups {
		var clients, args []string
		for _, c := range g.Clients {
			clients = append(clients, fmt.Sprintf("%s:%d", c.Client, c.Calls))
		}
		for _, a := range g.ArgNames {
			args = append(args, fmt.Sprintf("[%s]x%d", strings.Join(a.Names, " "), a.Count))
		}
		rows = append(rows, fmt.Sprintf("%s %q %s no=%v %q count %d repeated %d clients %s args=%s", g.Name, g.Message, g.Kind,
			g.NoMessage, g.Example, g.Count, g.Repeated, strings.Join(clients, ","), strings.Join(args, ",")))
	}
	want := `run_select "Invalid column name '…'" invalid no=false "Invalid column name 'x'" count 4 repeated 1 clients cc:3,codex:1 args=[db sql]x2,[sql]x1
run_select "" unknown no=true "" count 2 repeated 1 clients cc:2 args=
late "boom" other no=false "boom" count 1 repeated 0 clients cc:1 args=[]x1`
	if got := strings.Join(rows, "\n"); got != want {
		t.Fatalf("groups:\n%s\nwant:\n%s", got, want)
	}
	if g := r.Groups[0]; !g.First.Equal(nine) || !g.Last.Equal(nine.Add(5*time.Minute+10*time.Second)) {
		t.Errorf("first %v, last %v", g.First, g.Last)
	}
	// Newest first; the wait runs from the previous failure's end (100 ms after its start).
	if p := r.Repeats; len(p) != 2 || p[0].AfterMs != 30000 || p[0].Kind != "unknown" || p[0].Message != "" ||
		p[1].AfterMs != 19900 || p[1].Session != "s1" || p[1].Message != "Invalid column name '…'" {
		t.Fatalf("repeats %+v", p)
	}
	if r := errorsOf(dir, w, "", 10); r.Repeated != 0 || len(r.Repeats) != 0 {
		t.Errorf("within 10 s: %d repeated", r.Repeated)
	}
	if r := errorsOf(dir, w, "codex", 60); r.Failed != 1 || r.GroupsTotal != 1 || r.Repeated != 0 {
		t.Errorf("client codex: failed %d, groups %d, repeated %d", r.Failed, r.GroupsTotal, r.Repeated)
	}
	// The oldest day file is after the range's start: the figures are partial.
	w, err = rangeWindow("2026-06-08", "2026-06-10", now)
	if err != nil {
		t.Fatal(err)
	}
	if r := errorsOf(dir, w, "", 60); r.Covered || r.Failed != 8 {
		t.Errorf("from 2026-06-08: covered %v, failed %d", r.Covered, r.Failed)
	}
}

func TestErrorsEndpoint(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeDay(t, dir, now.Format(time.DateOnly), callRecord{Time: now.Add(-time.Minute), Client: "cc", Server: "db", Method: "tools/call",
		Name: "x", Status: "error", Code: -32602, ErrorText: "bad value 3", ArgNames: []string{"a"}})
	ts := httptest.NewServer(newMux(&registry{logDir: dir}, newGuard(defaultAddr, nil, "")))
	t.Cleanup(ts.Close)
	get := func(path string) (int, map[string]any) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}
	for _, q := range []string{"", "?period=1y", "?period=7d&within=0", "?period=7d&within=x", "?period=7d&within=3601",
		"?period=7d&from=2026-01-01&to=2026-01-02"} {
		if code, _ := get("/admin/analysis/errors" + q); code != http.StatusBadRequest {
			t.Errorf("%q: %d, want 400", q, code)
		}
	}
	code, body := get("/admin/analysis/errors?period=7d&within=30&client=")
	if code != http.StatusOK {
		t.Fatalf("errors: %d", code)
	}
	has := func(what string, m map[string]any, keys ...string) {
		t.Helper()
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				t.Errorf("%s without %s: %v", what, k, m)
			}
		}
	}
	has("answer", body, "period", "from", "to", "covered", "within", "failed", "noMessage", "repeated", "groupsTotal", "groups", "repeats")
	if body["within"] != 30.0 || body["failed"] != 1.0 {
		t.Errorf("within %v, failed %v", body["within"], body["failed"])
	}
	if p, ok := body["repeats"].([]any); !ok || len(p) != 0 {
		t.Errorf("repeats %v, want []", body["repeats"])
	}
	groups, _ := body["groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("groups %v", body["groups"])
	}
	g, _ := groups[0].(map[string]any)
	has("group", g, "server", "method", "name", "message", "noMessage", "example", "kind", "count", "repeated", "first", "last", "clients", "argNames")
	if g["kind"] != "invalid" || g["message"] != "bad value <n>" || g["example"] != "bad value 3" {
		t.Errorf("group %v", g)
	}
}
