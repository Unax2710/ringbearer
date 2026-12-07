package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"unsafe"
)

// localTime parses "2026-06-08 23:59" in the relay's zone. The tests' dates have no DST change.
func localTime(tb testing.TB, s string) time.Time {
	tb.Helper()
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
	if err != nil {
		tb.Fatal(err)
	}
	return t
}

// writeDay writes a day file as the writer does, each line after a newline: callRecord and eventRecord values, or a
// raw string (a line cut short, an unreadable one). A call without a seq gets its place in the file.
func writeDay(tb testing.TB, dir, day string, lines ...any) {
	tb.Helper()
	var b []byte
	for i, l := range lines {
		switch v := l.(type) {
		case string:
			b = append(append(b, '\n'), v...)
		case callRecord:
			if v.Seq == 0 {
				v.Seq = int64(i + 1)
			}
			b = append(append(b, '\n'), mustJSON(v)...)
		default:
			b = append(append(b, '\n'), mustJSON(v)...)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "calls-"+day+".jsonl"), b, 0o600); err != nil {
		tb.Fatal(err)
	}
}

// toolRow sums up a row of the tools table.
func toolRow(s *toolStats) string {
	return fmt.Sprintf("%s %s %q calls %d requests %d errors %d replayed %d p50 %g p90 %g avg %d max %d",
		s.Server, s.Method, s.Name, s.Calls, s.Requests, s.Errors, s.Replayed, s.P50Ms, s.P90Ms, s.AvgBytes, s.MaxBytes)
}

func overviewOf(t *testing.T, c *statsCache, dir string, now time.Time, period, client string) *overview {
	t.Helper()
	w, err := newWindow(period, now)
	if err != nil {
		t.Fatal(err)
	}
	return c.overview(dir, now, w, client)
}

func rangeOf(t *testing.T, c *statsCache, dir string, now time.Time, from, to, client string) *overview {
	t.Helper()
	w, err := rangeWindow(from, to, now)
	if err != nil {
		t.Fatal(err)
	}
	return c.overview(dir, now, w, client)
}

// Four day files written by hand: the calls of the period, of the previous one, and the lines that are not calls.
// The oldest, without a call, starts the history on the previous period's first day (2026-05-28 09:00).
func TestAnalysisCounts(t *testing.T) {
	dir := t.TempDir()
	call := func(when, method, name, status string, ms float64, bytes int) callRecord {
		return callRecord{Time: localTime(t, when), Client: "cc", Server: "db", Method: method, Name: name, Ms: ms, Status: status, Bytes: bytes}
	}
	writeDay(t, dir, "2026-05-28", eventRecord{Time: localTime(t, "2026-05-28 08:00"), Event: "relay start", Detail: "0.8.0"})
	writeDay(t, dir, "2026-06-03", call("2026-06-03 12:00", "tools/call", "run_select", "ok", 7, 70))
	writeDay(t, dir, "2026-06-08",
		call("2026-06-08 09:00", "initialize", "", "ok", 1, 100),
		call("2026-06-08 09:01", "notifications/initialized", "", "ok", 0.5, 0),
		call("2026-06-08 09:02", "tools/call", "run_select", "ok", 10, 200),
		call("2026-06-08 09:03", "tools/call", "run_select", "error", 20, 50),
		call("2026-06-08 09:04", "tools/call", "run_select", "tool error", 30, 300),
		call("2026-06-08 09:05", "tools/call", "run_select", "cancelled", 1000, 0),
		call("2026-06-08 09:06", "tools/call", "run_select", "replayed", 40, 0),
		eventRecord{Time: localTime(t, "2026-06-08 09:30"), Event: "crash", Server: "db", Detail: "exit status 1"},
		eventRecord{Time: localTime(t, "2026-06-08 09:31"), Event: "start", Server: "db"},
		eventRecord{Time: localTime(t, "2026-06-08 09:32"), Event: "tools", Server: "db", Tools: []string{"run_select"}, Bytes: 99},
		`{"seq":99,"time":"2026-06-08T10:00:00`,
		`not json`)
	other := call("2026-06-10 12:00", "tools/call", "read", "ok", 5, 100)
	other.Client, other.Server = "codex", "fs"
	writeDay(t, dir, "2026-06-10",
		eventRecord{Time: localTime(t, "2026-06-10 08:00"), Event: "relay start", Detail: "0.8.0"},
		call("2026-06-10 10:00", "tools/call", "run_select", "ok", 40, 1000),
		call("2026-06-10 11:00", "tools/list", "", "ok", 2, 500),
		other)

	now := localTime(t, "2026-06-10 15:00")
	o := overviewOf(t, &statsCache{}, dir, now, "7d", "")
	if o.Period != "7d" || o.Bucket != "day" || !o.From.Equal(localTime(t, "2026-06-04 00:00")) || !o.To.Equal(now) || o.Truncated {
		t.Errorf("period %s, bucket %s, from %s, to %s, truncated %v", o.Period, o.Bucket, o.From, o.To, o.Truncated)
	}
	// Bytes holds every response, initialize's 100 included; CallBytes and ListBytes only their method's.
	if want := (statTotals{Calls: 9, Requests: 7, Errors: 2, Bytes: 2250, CallBytes: 1650, ListBytes: 500, Replayed: 1}); o.Totals != want {
		t.Errorf("totals %+v, want %+v", o.Totals, want)
	}
	if want := (statTotals{Calls: 1, Requests: 1, Bytes: 70, CallBytes: 70}); o.Prev == nil || *o.Prev != want {
		t.Errorf("prev %+v, want %+v", o.Prev, want)
	}
	days := []statTotals{{}, {}, {}, {}, {Calls: 6, Requests: 4, Errors: 2, Bytes: 650, CallBytes: 550, Replayed: 1}, {}, {Calls: 3, Requests: 3, Bytes: 1600, CallBytes: 1100, ListBytes: 500}}
	if len(o.Buckets) != len(days) {
		t.Fatalf("%d buckets, want %d", len(o.Buckets), len(days))
	}
	for i, b := range o.Buckets {
		if !b.Start.Equal(time.Date(2026, 6, 4+i, 0, 0, 0, 0, time.Local)) || b.statTotals != days[i] {
			t.Errorf("bucket %d: %s %+v, want %+v", i, b.Start, b.statTotals, days[i])
		}
	}
	if !o.First.Equal(localTime(t, "2026-06-03 12:00")) {
		t.Errorf("first %s", o.First)
	}
	if !slices.Equal(o.Clients, []string{"cc", "codex"}) {
		t.Errorf("clients %v", o.Clients)
	}
	var events []string
	for _, e := range o.Events {
		events = append(events, e.Event)
	}
	if !slices.Equal(events, []string{"crash", "relay start"}) {
		t.Errorf("events %v", events)
	}
	if want := []serverCalls{{"db", 8}, {"fs", 1}}; !slices.Equal(o.Servers, want) {
		t.Errorf("servers %v, want %v", o.Servers, want)
	}
	// run_select: durations 10 20 30 40 (cancelled and replayed left out), sizes 200 50 300 1000 (avg 387.5).
	// Sizes are of tools/call only: initialize and tools/list show none.
	want := []string{
		`db tools/call "run_select" calls 5 requests 5 errors 2 replayed 1 p50 20 p90 40 avg 388 max 1000`,
		`db initialize "" calls 1 requests 0 errors 0 replayed 0 p50 1 p90 1 avg 0 max 0`,
		`db notifications/initialized "" calls 1 requests 0 errors 0 replayed 0 p50 0.5 p90 0.5 avg 0 max 0`,
		`db tools/list "" calls 1 requests 1 errors 0 replayed 0 p50 2 p90 2 avg 0 max 0`,
		`fs tools/call "read" calls 1 requests 1 errors 0 replayed 0 p50 5 p90 5 avg 100 max 100`,
	}
	var got []string
	for _, s := range o.Tools {
		got = append(got, toolRow(s))
	}
	if !slices.Equal(got, want) {
		t.Errorf("tools:\n%v\nwant:\n%v", got, want)
	}
}

// A call goes to the day of its time, whatever the file: started at 23:59 and written after midnight, or written
// in the newest file after the clock was set back. A time past now is not counted.
func TestAnalysisMidnight(t *testing.T) {
	dir := t.TempDir()
	call := func(when string) callRecord {
		return callRecord{Time: localTime(t, when), Client: "cc", Server: "db", Method: "tools/call", Name: "x", Status: "ok"}
	}
	writeDay(t, dir, "2026-05-28", eventRecord{Time: localTime(t, "2026-05-28 08:00"), Event: "relay start"})
	writeDay(t, dir, "2026-06-04", call("2026-06-03 23:59"))
	writeDay(t, dir, "2026-06-09", call("2026-06-08 23:59"))
	writeDay(t, dir, "2026-06-10", call("2026-06-05 10:00"), call("2026-06-11 09:00"))
	o := overviewOf(t, &statsCache{}, dir, localTime(t, "2026-06-10 15:00"), "7d", "")
	var got []int
	for _, b := range o.Buckets {
		got = append(got, b.Calls)
	}
	if want := []int{0, 1, 0, 0, 1, 0, 0}; !slices.Equal(got, want) {
		t.Errorf("calls per day %v, want %v", got, want)
	}
	if o.Totals.Calls != 2 || o.Prev == nil || o.Prev.Calls != 1 {
		t.Errorf("totals %+v, prev %+v", o.Totals, o.Prev)
	}
}

// 24 hours: one-hour buckets from the full hour 23 hours before now.
func TestAnalysisHours(t *testing.T) {
	dir := t.TempDir()
	call := func(when string) callRecord {
		return callRecord{Time: localTime(t, when), Client: "cc", Server: "db", Method: "tools/call", Name: "x", Status: "ok"}
	}
	writeDay(t, dir, "2026-06-08", eventRecord{Time: localTime(t, "2026-06-08 08:00"), Event: "relay start"})
	writeDay(t, dir, "2026-06-09", call("2026-06-09 15:59"), call("2026-06-09 16:00"))
	writeDay(t, dir, "2026-06-10", call("2026-06-10 15:10"))
	o := overviewOf(t, &statsCache{}, dir, localTime(t, "2026-06-10 15:20"), "24h", "")
	if o.Bucket != "hour" || len(o.Buckets) != 24 || !o.From.Equal(localTime(t, "2026-06-09 16:00")) || !o.Buckets[23].Start.Equal(localTime(t, "2026-06-10 15:00")) {
		t.Fatalf("bucket %s, %d buckets, from %s", o.Bucket, len(o.Buckets), o.From)
	}
	if o.Buckets[0].Calls != 1 || o.Buckets[23].Calls != 1 || o.Totals.Calls != 2 || o.Prev == nil || o.Prev.Calls != 1 {
		t.Errorf("first hour %d, last hour %d, totals %+v, prev %+v", o.Buckets[0].Calls, o.Buckets[23].Calls, o.Totals, o.Prev)
	}
}

// The previous period (from 2026-05-28 09:00 here) is left out while the day files start after its first day, even
// with calls in it: its start may have been deleted. A file of that day, even without a call, brings it back.
func TestAnalysisPrevNotCovered(t *testing.T) {
	dir := t.TempDir()
	call := func(when string) callRecord {
		return callRecord{Time: localTime(t, when), Client: "cc", Server: "db", Method: "tools/call", Name: "x", Status: "ok"}
	}
	writeDay(t, dir, "2026-05-29", call("2026-05-29 10:00"))
	writeDay(t, dir, "2026-06-10", call("2026-06-10 10:00"))
	now := localTime(t, "2026-06-10 15:00")
	if o := overviewOf(t, &statsCache{}, dir, now, "7d", ""); o.Totals.Calls != 1 || o.Prev != nil {
		t.Errorf("history from 2026-05-29: totals %+v, prev %+v", o.Totals, o.Prev)
	}
	writeDay(t, dir, "2026-05-28", eventRecord{Time: localTime(t, "2026-05-28 08:00"), Event: "relay start"})
	if o := overviewOf(t, &statsCache{}, dir, now, "7d", ""); o.Totals.Calls != 1 || o.Prev == nil || o.Prev.Calls != 1 {
		t.Errorf("history from 2026-05-28: totals %+v, prev %+v", o.Totals, o.Prev)
	}
}

// The client filter applies to the figures, not to the list of clients nor to the markers.
func TestAnalysisClientFilter(t *testing.T) {
	dir := t.TempDir()
	call := func(when, client, status string, bytes int) callRecord {
		return callRecord{Time: localTime(t, when), Client: client, Server: "db", Method: "tools/call", Name: "x", Status: status, Bytes: bytes}
	}
	writeDay(t, dir, "2026-05-28", eventRecord{Time: localTime(t, "2026-05-28 08:00"), Event: "relay start"})
	writeDay(t, dir, "2026-06-03", call("2026-06-03 10:00", "cc", "ok", 1), call("2026-06-03 11:00", "codex", "ok", 2))
	writeDay(t, dir, "2026-06-10",
		call("2026-06-10 09:00", "cc", "ok", 10),
		call("2026-06-10 09:01", "codex", "error", 20),
		call("2026-06-10 09:02", "codex", "ok", 30),
		eventRecord{Time: localTime(t, "2026-06-10 09:30"), Event: "crash", Server: "db"})
	now := localTime(t, "2026-06-10 15:00")
	c := &statsCache{}
	o := overviewOf(t, c, dir, now, "7d", "codex")
	if want := (statTotals{Calls: 2, Requests: 2, Errors: 1, Bytes: 50, CallBytes: 50}); o.Totals != want {
		t.Errorf("totals %+v, want %+v", o.Totals, want)
	}
	if o.Prev == nil || *o.Prev != (statTotals{Calls: 1, Requests: 1, Bytes: 2, CallBytes: 2}) {
		t.Errorf("prev %+v", o.Prev)
	}
	if !slices.Equal(o.Clients, []string{"cc", "codex"}) || len(o.Events) != 1 {
		t.Errorf("clients %v, events %v", o.Clients, o.Events)
	}
	if len(o.Tools) != 1 || o.Tools[0].Calls != 2 || !slices.Equal(o.Servers, []serverCalls{{"db", 2}}) {
		t.Errorf("tools %v, servers %v", o.Tools, o.Servers)
	}
	o = overviewOf(t, c, dir, now, "7d", "nobody")
	if o.Totals != (statTotals{}) || o.Prev != nil || len(o.Tools) != 0 || len(o.Clients) != 2 || len(o.Events) != 1 {
		t.Errorf("an unknown client: totals %+v, prev %+v, tools %v, clients %v, events %v", o.Totals, o.Prev, o.Tools, o.Clients, o.Events)
	}
}

// One tool's detail: its errors grouped by text, its duplicates, its clients, its heaviest responses, its markers.
// The same tool name on another server, and another tool with the same arguments, are left out.
func TestAnalysisTool(t *testing.T) {
	dir := t.TempDir()
	call := func(when, client, status string, ms float64, bytes int, hash string) callRecord {
		return callRecord{Time: localTime(t, when), Client: client, Server: "db", Method: "tools/call", Name: "run_select", Ms: ms, Status: status, Bytes: bytes, ArgsHash: hash}
	}
	h1, h2, h3 := "00000000000000a1", "00000000000000a2", "00000000000000a3"
	lines := []any{
		call("2026-06-09 09:00", "cc", "ok", 1, 500, h1),
		call("2026-06-09 09:10", "cc", "ok", 2, 900, h1),
		call("2026-06-09 09:20", "codex", "ok", 3, 900, h1),
		call("2026-06-09 09:30", "cc", "ok", 4, 100, h1),
		call("2026-06-09 09:40", "cc", "ok", 5, 700, h2),
		call("2026-06-09 09:50", "cc", "ok", 6, 800, h2),
		call("2026-06-09 10:00", "cc", "ok", 7, 50, h3),
		call("2026-06-09 10:10", "cc", "cancelled", 5000, 0, ""),
		call("2026-06-09 10:20", "cc", "replayed", 9999, 0, ""),
		eventRecord{Time: localTime(t, "2026-06-09 07:00"), Event: "relay start"},
		eventRecord{Time: localTime(t, "2026-06-09 07:10"), Event: "crash", Server: "db"},
		eventRecord{Time: localTime(t, "2026-06-09 07:20"), Event: "crash", Server: "fs"},
		eventRecord{Time: localTime(t, "2026-06-09 07:30"), Event: "config", Server: "db", Detail: "changed"},
		eventRecord{Time: localTime(t, "2026-06-09 07:40"), Event: "start", Server: "db"},
	}
	// 30 errors at 100 to 129 ms: bad column 3 times, timeout 3 times, no message, abc, then e00 to e21 once each.
	for i := range 30 {
		status, text := "error", fmt.Sprintf("e%02d", i-8)
		switch {
		case i < 3:
			text = "bad column"
		case i < 6:
			status, text = "tool error", "timeout"
		case i == 6:
			text = ""
		case i == 7:
			text = "abc"
		}
		c := call(fmt.Sprintf("2026-06-09 08:%02d", i), "cc", status, float64(100+i), 0, "")
		c.ErrorText = text
		lines = append(lines, c)
	}
	elsewhere := call("2026-06-09 11:00", "cc", "ok", 1, 99999, "")
	elsewhere.Server = "fs"
	other := call("2026-06-09 11:10", "cc", "ok", 1, 99999, h1)
	other.Name = "describe"
	lines = append(lines, elsewhere, other)
	writeDay(t, dir, "2026-06-09", lines...)

	d, err := (&statsCache{}).tool(dir, localTime(t, "2026-06-10 15:00"), "7d", "", toolKey{"db", "tools/call", "run_select"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (statTotals{Calls: 38, Requests: 38, Errors: 30, Bytes: 3950, CallBytes: 3950, Replayed: 1}); d.Totals != want || d.Buckets[5].statTotals != want {
		t.Errorf("totals %+v, the day's %+v, want %+v", d.Totals, d.Buckets[5].statTotals, want)
	}
	if len(d.Errors) != maxErrors {
		t.Fatalf("%d error texts, want %d", len(d.Errors), maxErrors)
	}
	head := []errorCount{{"bad column", 3}, {"timeout", 3}, {"", 1}, {"abc", 1}, {"e00", 1}}
	if !slices.Equal(d.Errors[:5], head) || d.Errors[maxErrors-1] != (errorCount{"e15", 1}) {
		t.Errorf("errors %v", d.Errors)
	}
	if want := (duplicates{Repeated: 4, Groups: 2, Top: 4}); d.Duplicates != want {
		t.Errorf("duplicates %+v, want %+v", d.Duplicates, want)
	}
	if want := []clientCalls{{"cc", 37}, {"codex", 1}}; !slices.Equal(d.Clients, want) {
		t.Errorf("clients %v, want %v", d.Clients, want)
	}
	var heavy []string
	for _, h := range d.Heaviest {
		heavy = append(heavy, fmt.Sprintf("%s %s %d %g %s", h.Time.Format("15:04"), h.Client, h.Bytes, h.Ms, h.Status))
	}
	if want := []string{"09:20 codex 900 3 ok", "09:10 cc 900 2 ok", "09:50 cc 800 6 ok", "09:40 cc 700 5 ok", "09:00 cc 500 1 ok"}; !slices.Equal(heavy, want) {
		t.Errorf("heaviest %v, want %v", heavy, want)
	}
	// Durations 1 to 7 then 100 to 129, 37 of them: rank 19 is 111, rank 34 is 126.
	if d.P50Ms != 111 || d.P90Ms != 126 {
		t.Errorf("p50 %g, p90 %g", d.P50Ms, d.P90Ms)
	}
	var events []string
	for _, e := range d.Events {
		events = append(events, e.Event+" "+e.Server)
	}
	if want := []string{"relay start ", "crash db", "config db"}; !slices.Equal(events, want) {
		t.Errorf("events %v, want %v", events, want)
	}
}

// A finished day is read once; a day whose file changed is read again, and so is today's at each answer.
// A deleted file leaves the cache.
func TestAnalysisCache(t *testing.T) {
	dir := t.TempDir()
	call := func(when string) callRecord {
		return callRecord{Time: localTime(t, when), Client: "cc", Server: "db", Method: "tools/call", Name: "x", Status: "ok"}
	}
	writeDay(t, dir, "2026-06-08", call("2026-06-08 10:00"))
	writeDay(t, dir, "2026-06-10", call("2026-06-10 10:00"))
	c := &statsCache{}
	check := func(why string, reads, calls int) {
		t.Helper()
		o := overviewOf(t, c, dir, localTime(t, "2026-06-10 15:00"), "7d", "")
		if c.reads != reads || o.Totals.Calls != calls {
			t.Errorf("%s: %d reads, %d calls, want %d and %d", why, c.reads, o.Totals.Calls, reads, calls)
		}
	}
	check("cold", 2, 2)
	check("warm", 3, 2)
	writeDay(t, dir, "2026-06-08", call("2026-06-08 10:00"), call("2026-06-08 11:00"))
	check("a finished day changed", 5, 3)
	os.Remove(filepath.Join(dir, "calls-2026-06-08.jsonl"))
	check("a day deleted", 6, 1)
	if len(c.files) != 1 {
		t.Errorf("%d files in the cache, want 1", len(c.files))
	}
}

// Once the history is cleared, the analysis finds nothing: the cache does not keep the deleted days.
func TestAnalysisCleared(t *testing.T) {
	dir := t.TempDir()
	a := &activityLog{}
	a.persist(dir, defaultHistoryDays)
	t.Cleanup(func() { stopWriting(a) }) // before TempDir's: Windows cannot remove an open file
	a.add(callRecord{Time: time.Now(), Client: "cc", Server: "db", Method: "tools/call", Name: "x", Status: "ok"}, nil)
	a.event("db", "crash", "exit status 1")
	c := &statsCache{}
	analyse := func() *overview { return overviewOf(t, c, dir, time.Now(), "24h", "") }
	deadline := time.Now().Add(5 * time.Second)
	for o := analyse(); o.Totals.Calls != 1 || len(o.Events) != 1; o = analyse() {
		if time.Now().After(deadline) {
			t.Fatalf("the call and the crash never reached the analysis: %+v, %v", o.Totals, o.Events)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := a.clearHistory(); err != nil {
		t.Fatal(err)
	}
	o := analyse()
	if o.Totals != (statTotals{}) || len(o.Events) != 0 || len(o.Tools) != 0 || len(o.Clients) != 0 || len(c.files) != 0 {
		t.Errorf("after a clear: totals %+v, events %v, tools %v, clients %v, %d files cached", o.Totals, o.Events, o.Tools, o.Clients, len(c.files))
	}
}

// Both routes answer the JSON the dashboard reads, empty lists as [], and 400 to a wrong query.
func TestAnalysisEndpoint(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeDay(t, dir, now.Format(time.DateOnly), callRecord{Time: now.Add(-time.Minute), Client: "cc", Server: "db", Method: "tools/call", Name: "x", Status: "ok", Bytes: 10})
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
	for _, path := range []string{"/admin/analysis", "/admin/analysis?period=1y", "/admin/analysis/tool?period=7d&method=tools/call",
		"/admin/analysis/tool?period=7d&server=db", "/admin/analysis/tool?period=2d&server=db&method=tools/call"} {
		if code, _ := get(path); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", path, code)
		}
	}
	has := func(what string, v any, keys ...string) {
		t.Helper()
		m, _ := v.(map[string]any)
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				t.Errorf("%s without %s: %v", what, k, v)
			}
		}
	}
	empty := func(what string, v any) {
		t.Helper()
		if l, ok := v.([]any); !ok || len(l) != 0 {
			t.Errorf("%s: %v, want []", what, v)
		}
	}
	totals := []string{"calls", "requests", "errors", "bytes", "callBytes", "listBytes", "replayed"}

	code, o := get("/admin/analysis?period=7d&client=")
	if code != http.StatusOK {
		t.Fatalf("overview: %d", code)
	}
	has("overview", o, "period", "bucket", "from", "to", "first", "truncated", "covered", "clients", "totals", "buckets", "events", "servers", "tools")
	has("totals", o["totals"], totals...)
	if _, ok := o["prev"]; ok {
		t.Error("prev without a call before the period")
	}
	empty("events", o["events"])
	buckets, _ := o["buckets"].([]any)
	tools, _ := o["tools"].([]any)
	if len(buckets) != 7 || len(tools) != 1 {
		t.Fatalf("%d buckets, %d tools", len(buckets), len(tools))
	}
	has("bucket", buckets[0], append([]string{"start"}, totals...)...)
	has("tool", tools[0], "server", "method", "name", "calls", "requests", "errors", "replayed", "p50Ms", "p90Ms", "avgBytes", "maxBytes")
	if _, ok := tools[0].(map[string]any)["bytes"]; ok {
		t.Error("a tool row with bytes")
	}

	code, d := get("/admin/analysis/tool?period=24h&server=db&method=tools/call&name=x")
	if code != http.StatusOK {
		t.Fatalf("tool: %d", code)
	}
	has("tool detail", d, "period", "bucket", "from", "to", "truncated", "totals", "buckets", "events", "errors", "duplicates", "clients", "heaviest", "p50Ms", "p90Ms")
	has("duplicates", d["duplicates"], "repeated", "groups", "top")
	empty("errors", d["errors"])
	heavy, _ := d["heaviest"].([]any)
	if len(heavy) != 1 {
		t.Fatalf("heaviest %v", d["heaviest"])
	}
	has("heaviest", heavy[0], "time", "client", "bytes", "ms", "status")
}

// A range of days, both included: a call at 23:59 on the last day counts, one at midnight the next day does not.
// A range reaching today or later stops at now. Covered while the day files start no later than the range.
func TestAnalysisRange(t *testing.T) {
	dir := t.TempDir()
	call := func(when, client, method, name, status string, ms float64, bytes int) callRecord {
		return callRecord{Time: localTime(t, when), Client: client, Server: "db", Method: method, Name: name, Ms: ms, Status: status, Bytes: bytes}
	}
	writeDay(t, dir, "2026-06-01", eventRecord{Time: localTime(t, "2026-06-01 08:00"), Event: "relay start"})
	writeDay(t, dir, "2026-06-02", call("2026-06-02 10:00", "cc", "tools/call", "run_select", "ok", 5, 100))
	writeDay(t, dir, "2026-06-03",
		call("2026-06-03 09:00", "cc", "tools/call", "run_select", "ok", 10, 200),
		call("2026-06-03 09:30", "codex", "tools/call", "run_select", "error", 20, 50))
	writeDay(t, dir, "2026-06-05", call("2026-06-05 23:59", "cc", "tools/list", "", "ok", 2, 300))
	writeDay(t, dir, "2026-06-06", call("2026-06-06 00:00", "cc", "tools/call", "run_select", "ok", 1, 400))
	writeDay(t, dir, "2026-06-09", call("2026-06-09 12:00", "cc", "tools/call", "run_select", "ok", 1, 10))
	writeDay(t, dir, "2026-06-10",
		call("2026-06-10 10:00", "cc", "tools/call", "run_select", "ok", 1, 10),
		call("2026-06-10 16:00", "cc", "tools/call", "run_select", "ok", 1, 10))
	now := localTime(t, "2026-06-10 15:00")
	c := &statsCache{}

	o := rangeOf(t, c, dir, now, "2026-06-03", "2026-06-05", "")
	if c.reads != 5 { // the files up to 2026-06-06, the day after the range, not 2026-06-09 and 2026-06-10
		t.Errorf("%d files read, want 5", c.reads)
	}
	if o.Period != "range" || o.Bucket != "day" || !o.From.Equal(localTime(t, "2026-06-03 00:00")) || !o.To.Equal(localTime(t, "2026-06-06 00:00")) || !o.Covered {
		t.Errorf("period %s, bucket %s, from %s, to %s, covered %v", o.Period, o.Bucket, o.From, o.To, o.Covered)
	}
	if want := (statTotals{Calls: 3, Requests: 3, Errors: 1, Bytes: 550, CallBytes: 250, ListBytes: 300}); o.Totals != want {
		t.Errorf("totals %+v, want %+v", o.Totals, want)
	}
	days := []statTotals{{Calls: 2, Requests: 2, Errors: 1, Bytes: 250, CallBytes: 250}, {}, {Calls: 1, Requests: 1, Bytes: 300, ListBytes: 300}}
	if len(o.Buckets) != len(days) {
		t.Fatalf("%d buckets, want %d", len(o.Buckets), len(days))
	}
	for i, b := range o.Buckets {
		if !b.Start.Equal(time.Date(2026, 6, 3+i, 0, 0, 0, 0, time.Local)) || b.statTotals != days[i] {
			t.Errorf("bucket %d: %s %+v, want %+v", i, b.Start, b.statTotals, days[i])
		}
	}
	want := []string{
		`db tools/call "run_select" calls 2 requests 2 errors 1 replayed 0 p50 10 p90 20 avg 125 max 200`,
		`db tools/list "" calls 1 requests 1 errors 0 replayed 0 p50 2 p90 2 avg 0 max 0`,
	}
	var got []string
	for _, s := range o.Tools {
		got = append(got, toolRow(s))
	}
	if !slices.Equal(got, want) {
		t.Errorf("tools:\n%v\nwant:\n%v", got, want)
	}

	o = rangeOf(t, c, dir, now, "2026-06-03", "2026-06-05", "codex")
	if want := (statTotals{Calls: 1, Requests: 1, Errors: 1, Bytes: 50, CallBytes: 50}); o.Totals != want || len(o.Tools) != 1 || !slices.Equal(o.Clients, []string{"cc", "codex"}) {
		t.Errorf("codex: totals %+v, tools %v, clients %v", o.Totals, o.Tools, o.Clients)
	}

	for _, to := range []string{"2026-06-10", "2026-06-12"} {
		o = rangeOf(t, c, dir, now, "2026-06-09", to, "")
		if len(o.Buckets) != 2 || !o.Buckets[1].Start.Equal(localTime(t, "2026-06-10 00:00")) || !o.To.Equal(now) || o.Totals.Calls != 2 || o.Buckets[1].Calls != 1 {
			t.Errorf("to %s: %d buckets, to %s, totals %+v", to, len(o.Buckets), o.To, o.Totals)
		}
	}

	if o = rangeOf(t, c, dir, now, "2026-05-31", "2026-06-05", ""); o.Covered || o.Totals.Calls != 4 {
		t.Errorf("history from 2026-06-01, range from 2026-05-31: covered %v, totals %+v", o.Covered, o.Totals)
	}
	if o = rangeOf(t, &statsCache{}, t.TempDir(), now, "2026-06-03", "2026-06-05", ""); o.Covered {
		t.Error("covered without a day file")
	}
}

// A range through the route: 400 with the reason to a wrong one, the overview of the days otherwise.
func TestAnalysisRangeInvalid(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	day := func(n int) string { return now.AddDate(0, 0, n).Format(time.DateOnly) }
	writeDay(t, dir, day(-1), callRecord{Time: now.AddDate(0, 0, -1), Client: "cc", Server: "db", Method: "tools/call", Name: "x", Status: "ok"})
	ts := httptest.NewServer(newMux(&registry{logDir: dir}, newGuard(defaultAddr, nil, "")))
	t.Cleanup(ts.Close)
	get := func(query string) (int, string) {
		t.Helper()
		resp, err := http.Get(ts.URL + "/admin/analysis?" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, q := range []string{
		"period=7d&from=" + day(-1) + "&to=" + day(0),
		"period=7d&to=" + day(0),
		"from=" + day(-1),
		"to=" + day(0),
		"from=2026-13-01&to=" + day(0),
		"from=" + day(-1) + "&to=yesterday",
		"from=1969-12-31&to=1970-01-01",
		"from=" + day(0) + "&to=" + day(-1),
		"from=" + day(1) + "&to=" + day(2),
		"from=" + day(-1000) + "&to=" + day(0),
	} {
		if code, body := get(q); code != http.StatusBadRequest || body == "" {
			t.Errorf("%s: %d %q, want 400 with a reason", q, code, body)
		}
	}
	if code, body := get("from=" + day(-999) + "&to=" + day(0)); code != http.StatusOK {
		t.Errorf("1000 days: %d %s", code, body)
	}
	code, body := get("from=" + day(-1) + "&to=" + day(0) + "&client=cc")
	var o map[string]any
	if code != http.StatusOK || json.Unmarshal([]byte(body), &o) != nil {
		t.Fatalf("a valid range: %d %s", code, body)
	}
	buckets, _ := o["buckets"].([]any)
	totals, _ := o["totals"].(map[string]any)
	if o["period"] != "range" || o["bucket"] != "day" || o["covered"] != true || len(buckets) != 2 || totals["calls"] != 1.0 {
		t.Errorf("a valid range: %s", body)
	}
}

// write45Days writes 45 days up to now's, each: a crash, a server start, a replayed call, then 3000 tools/call calls
// from 08:00, 10 s apart. Call i is an error when i%10 == 0 (errorText e0, e1, e2 by i/10%3), cancelled when
// i%10 == 5 (no response), ok otherwise; ms i%100 + 1; 100 bytes unless cancelled; argsHash i%1000 + 1.
func write45Days(tb testing.TB, dir string, now time.Time) {
	tb.Helper()
	for d := range 45 {
		day := time.Date(now.Year(), now.Month(), now.Day()-d, 0, 0, 0, 0, time.Local)
		lines := []any{
			eventRecord{Time: day.Add(7 * time.Hour), Event: "crash", Server: "db", Detail: "exit status 1"},
			eventRecord{Time: day.Add(7 * time.Hour), Event: "start", Server: "db"},
			callRecord{Time: day.Add(7*time.Hour + 30*time.Minute), Client: "cc", Server: "db", Method: "tools/call", Name: "run_select", Ms: 1, Status: "replayed"},
		}
		for i := range 3000 {
			c := callRecord{Time: day.Add(8*time.Hour + time.Duration(i)*10*time.Second), Client: "cc", Server: "db", Method: "tools/call", Name: "run_select", Ms: float64(i%100 + 1), Status: "ok", Bytes: 100, ArgsHash: fmt.Sprintf("%016x", i%1000+1)}
			switch i % 10 {
			case 0:
				c.Status, c.ErrorText = "error", fmt.Sprintf("e%d", i/10%3)
			case 5:
				c.Status, c.Bytes = "cancelled", 0
			}
			lines = append(lines, c)
		}
		writeDay(tb, dir, day.Format(time.DateOnly), lines...)
	}
}

// 135 000 calls over 45 days, the figures known in closed form. Durations: each of 1..100 but 6, 16..96 (cancelled)
// appears 1350 times, 121 500 in all: rank 60 750 is the 45th of the 90 values, 50; rank 109 350 the 81st, 90.
func TestAnalysis45Days(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 30, 23, 30, 0, 0, time.Local)
	write45Days(t, dir, now)
	c := &statsCache{}
	start := time.Now()
	overviewOf(t, c, dir, now, "45d", "")
	t.Logf("cold: %s", time.Since(start))
	start = time.Now()
	o := overviewOf(t, c, dir, now, "45d", "")
	t.Logf("warm: %s", time.Since(start))

	if want := (statTotals{Calls: 135000, Requests: 135000, Errors: 13500, Bytes: 12150000, CallBytes: 12150000, Replayed: 45}); o.Totals != want {
		t.Errorf("totals %+v, want %+v", o.Totals, want)
	}
	day := statTotals{Calls: 3000, Requests: 3000, Errors: 300, Bytes: 270000, CallBytes: 270000, Replayed: 1}
	if len(o.Buckets) != 45 || !o.From.Equal(time.Date(2026, 5, 17, 0, 0, 0, 0, time.Local)) {
		t.Fatalf("%d buckets from %s", len(o.Buckets), o.From)
	}
	for i, b := range o.Buckets {
		if b.statTotals != day {
			t.Fatalf("day %d: %+v, want %+v", i, b.statTotals, day)
		}
	}
	if o.Prev != nil || o.Truncated || !o.First.Equal(time.Date(2026, 5, 17, 7, 30, 0, 0, time.Local)) || len(o.Events) != 45 {
		t.Errorf("prev %+v, truncated %v, first %s, %d events", o.Prev, o.Truncated, o.First, len(o.Events))
	}
	want := `db tools/call "run_select" calls 135000 requests 135000 errors 13500 replayed 45 p50 50 p90 90 avg 100 max 100`
	if len(o.Tools) != 1 || toolRow(o.Tools[0]) != want {
		t.Fatalf("tools %v", o.Tools)
	}

	start = time.Now()
	d, err := c.tool(dir, now, "45d", "", toolKey{"db", "tools/call", "run_select"})
	t.Logf("tool detail, warm: %s", time.Since(start))
	if err != nil {
		t.Fatal(err)
	}
	if want := []errorCount{{"e0", 4500}, {"e1", 4500}, {"e2", 4500}}; !slices.Equal(d.Errors, want) {
		t.Errorf("errors %v, want %v", d.Errors, want)
	}
	if want := (duplicates{Repeated: 134000, Groups: 1000, Top: 135}); d.Duplicates != want {
		t.Errorf("duplicates %+v, want %+v", d.Duplicates, want)
	}
	if d.P50Ms != 50 || d.P90Ms != 90 || !slices.Equal(d.Clients, []clientCalls{{"cc", 135000}}) {
		t.Errorf("p50 %g, p90 %g, clients %v", d.P50Ms, d.P90Ms, d.Clients)
	}
	// The last day's last calls, 2995 cancelled.
	var heavy []time.Duration
	for _, h := range d.Heaviest {
		heavy = append(heavy, h.Time.Sub(time.Date(2026, 6, 30, 8, 0, 0, 0, time.Local))/(10*time.Second))
	}
	if want := []time.Duration{2999, 2998, 2997, 2996, 2994}; !slices.Equal(heavy, want) {
		t.Errorf("heaviest calls %v, want %v", heavy, want)
	}
}

// cleanupRow sums up a row of the Cleanup screen, "-" for a server without a list.
func cleanupRow(s *cleanupServer) string {
	listed := "-"
	if !s.Listed.IsZero() {
		listed = s.Listed.Format("01-02 15:04")
	}
	return fmt.Sprintf("%s listed %s tools %d partial %v bytes %d used %d unused %v lists %d cached %d wakes %d avg %g max %g",
		s.Server, listed, s.Tools, s.Partial, s.ListBytes, s.Used, s.Unused, s.ListCalls, s.ListCached, s.Wakes, s.WakeAvgMs, s.WakeMaxMs)
}

func cleanupOf(t *testing.T, c *statsCache, dir string, now time.Time, period, client string, servers ...string) (*cleanupReport, []string) {
	t.Helper()
	r, err := c.cleanup(dir, now, period, client, servers)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, s := range r.Servers {
		rows = append(rows, cleanupRow(s))
	}
	return r, rows
}

// Three day files written by hand, the period from 2026-06-04: a listed tool is used once called in the period, in
// error too, not replayed; a tool called but not listed counts nowhere. The client filter applies to the calls, not
// to the list. A server only in the history has no row; one configured without a list or a call has one.
func TestAnalysisCleanup(t *testing.T) {
	dir := t.TempDir()
	call := func(when, client, server, method, name, status string, wakeMs float64, cached bool) callRecord {
		return callRecord{Time: localTime(t, when), Client: client, Server: server, Method: method, Name: name, Status: status, WakeMs: wakeMs, Cached: cached}
	}
	list := func(when, server string, bytes int, tools ...string) eventRecord {
		return eventRecord{Time: localTime(t, when), Event: "tools", Server: server, Tools: tools, Bytes: bytes}
	}
	writeDay(t, dir, "2026-06-03",
		call("2026-06-03 10:00", "cc", "db", "tools/call", "journal", "ok", 9000, false),
		call("2026-06-03 10:01", "cc", "db", "tools/list", "", "ok", 0, true))
	writeDay(t, dir, "2026-06-08",
		list("2026-06-08 09:00", "db", 3000, "run_select", "describe", "plan_write", "apply_write", "journal", "find_customer"),
		list("2026-06-08 09:00", "gone", 10, "x"),
		call("2026-06-08 09:01", "cc", "db", "tools/list", "", "ok", 2000, false),
		call("2026-06-08 09:02", "cc", "db", "tools/list", "", "ok", 0, true),
		call("2026-06-08 09:03", "cc", "db", "tools/list", "", "ok", 0, true),
		call("2026-06-08 09:04", "codex", "db", "tools/list", "", "ok", 0, false),
		call("2026-06-08 09:05", "cc", "db", "tools/call", "run_select", "ok", 0, false),
		call("2026-06-08 09:06", "cc", "db", "tools/call", "plan_write", "error", 0, false),
		call("2026-06-08 09:07", "cc", "db", "tools/call", "apply_write", "replayed", 7000, false),
		call("2026-06-08 09:08", "codex", "db", "tools/call", "describe", "ok", 1000.5, false),
		call("2026-06-08 09:09", "cc", "db", "tools/call", "not_listed", "ok", 0, false),
		call("2026-06-08 09:10", "cc", "gone", "tools/call", "x", "ok", 0, false),
		call("2026-06-08 09:11", "cc", "fs", "tools/list", "", "ok", 0, false))
	writeDay(t, dir, "2026-06-10",
		call("2026-06-10 10:00", "cc", "db", "tools/call", "run_select", "tool error", 3000, false),
		call("2026-06-10 16:00", "cc", "db", "tools/call", "find_customer", "ok", 0, false))

	now := localTime(t, "2026-06-10 15:00")
	c := &statsCache{}
	r, rows := cleanupOf(t, c, dir, now, "7d", "", "db", "fs")
	if r.Period != "7d" || !r.From.Equal(localTime(t, "2026-06-04 00:00")) || !r.To.Equal(now) || r.Truncated || !r.Covered {
		t.Errorf("period %s, from %s, to %s, truncated %v, covered %v", r.Period, r.From, r.To, r.Truncated, r.Covered)
	}
	// Wakes 2000, 1000.5 and 3000: 6000.5 / 3 is 2000.1666..., 2000.167 to the µs.
	want := []string{
		"db listed 06-08 09:00 tools 6 partial false bytes 3000 used 3 unused [apply_write find_customer journal] lists 4 cached 2 wakes 3 avg 2000.167 max 3000",
		"fs listed - tools 0 partial false bytes 0 used 0 unused [] lists 1 cached 0 wakes 0 avg 0 max 0",
	}
	if !slices.Equal(rows, want) {
		t.Errorf("rows:\n%v\nwant:\n%v", rows, want)
	}
	// cc alone: codex's describe is unused, its list call and its wake left out; wakes 2000 and 3000.
	_, rows = cleanupOf(t, c, dir, now, "7d", "cc", "db", "fs")
	want = []string{
		"db listed 06-08 09:00 tools 6 partial false bytes 3000 used 2 unused [apply_write describe find_customer journal] lists 3 cached 2 wakes 2 avg 2500 max 3000",
		"fs listed - tools 0 partial false bytes 0 used 0 unused [] lists 1 cached 0 wakes 0 avg 0 max 0",
	}
	if !slices.Equal(rows, want) {
		t.Errorf("cc's rows:\n%v\nwant:\n%v", rows, want)
	}
}

// A server's list is its newest by time, across days and within a day whatever the order of the lines. A list from
// before the period counts, partial or not.
func TestAnalysisCleanupLists(t *testing.T) {
	dir := t.TempDir()
	list := func(when, server string, bytes int, partial bool, tools ...string) eventRecord {
		return eventRecord{Time: localTime(t, when), Event: "tools", Server: server, Tools: tools, Bytes: bytes, Partial: partial}
	}
	writeDay(t, dir, "2026-06-01",
		list("2026-06-01 10:00", "a", 100, false, "old"),
		list("2026-06-01 10:00", "b", 50, false, "b_old"))
	writeDay(t, dir, "2026-06-05",
		list("2026-06-05 09:00", "a", 200, false, "y", "x"),
		list("2026-06-05 08:00", "a", 300, false, "z"),
		list("2026-06-05 12:00", "c", 900, true, "r", "p", "q"))
	writeDay(t, dir, "2026-06-10",
		list("2026-06-10 11:00", "b", 70, false, "b2", "b1"),
		callRecord{Time: localTime(t, "2026-06-10 10:00"), Client: "cc", Server: "a", Method: "tools/call", Name: "y", Status: "ok"})

	_, rows := cleanupOf(t, &statsCache{}, dir, localTime(t, "2026-06-10 15:00"), "24h", "", "a", "b", "c")
	want := []string{
		"a listed 06-05 09:00 tools 2 partial false bytes 200 used 1 unused [x] lists 0 cached 0 wakes 0 avg 0 max 0",
		"b listed 06-10 11:00 tools 2 partial false bytes 70 used 0 unused [b1 b2] lists 0 cached 0 wakes 0 avg 0 max 0",
		"c listed 06-05 12:00 tools 3 partial true bytes 900 used 0 unused [p q r] lists 0 cached 0 wakes 0 avg 0 max 0",
	}
	if !slices.Equal(rows, want) {
		t.Errorf("rows:\n%v\nwant:\n%v", rows, want)
	}
}

// The route answers the contract's JSON: a row per server configured now, even without a list (listed left out,
// unused []), none for a server only in the history; 400 to a missing or wrong period.
func TestAnalysisCleanupEndpoint(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeDay(t, dir, now.Format(time.DateOnly),
		eventRecord{Time: now.Add(-2 * time.Minute), Event: "tools", Server: "fs", Tools: []string{"read"}, Bytes: 40},
		callRecord{Time: now.Add(-time.Minute), Client: "cc", Server: "db", Method: "tools/list", Status: "ok", Cached: true})
	reg := &registry{logDir: dir, servers: map[string]*server{"db": {name: "db"}}}
	ts := httptest.NewServer(newMux(reg, newGuard(defaultAddr, nil, "")))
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
	for _, path := range []string{"/admin/analysis/cleanup", "/admin/analysis/cleanup?period=1y"} {
		if code, _ := get(path); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", path, code)
		}
	}
	code, body := get("/admin/analysis/cleanup?period=7d&client=")
	if code != http.StatusOK {
		t.Fatalf("cleanup: %d", code)
	}
	for _, k := range []string{"period", "from", "to", "truncated", "covered", "servers"} {
		if _, ok := body[k]; !ok {
			t.Errorf("cleanup without %s: %v", k, body)
		}
	}
	servers, _ := body["servers"].([]any)
	if len(servers) != 1 {
		t.Fatalf("servers %v, want db's row only", body["servers"])
	}
	row, _ := servers[0].(map[string]any)
	for _, k := range []string{"server", "tools", "partial", "listBytes", "used", "unused", "listCalls", "listCached", "wakes", "wakeAvgMs", "wakeMaxMs"} {
		if _, ok := row[k]; !ok {
			t.Errorf("row without %s: %v", k, row)
		}
	}
	if _, ok := row["listed"]; ok {
		t.Errorf("listed without a list: %v", row)
	}
	if unused, ok := row["unused"].([]any); !ok || len(unused) != 0 {
		t.Errorf("unused %v, want []", row["unused"])
	}
	if row["server"] != "db" || row["listCalls"] != 1.0 || row["listCached"] != 1.0 {
		t.Errorf("row %v, want db with 1 list call, cached", row)
	}
}

// The cache holds up to maxStatLines calls: a field added must not grow a line past 40 bytes.
func TestStatLineSize(t *testing.T) {
	if n := unsafe.Sizeof(statLine{}); n > 40 {
		t.Errorf("statLine is %d bytes, want 40 at most", n)
	}
}

// The overview's heaviest responses: tools/call only, all servers together, the period's own, without the cancelled
// and replayed calls; the largest first, the most recent first at equal size, then by server; the first five.
func TestAnalysisHeaviestResponses(t *testing.T) {
	dir := t.TempDir()
	call := func(when, server, method, name, status string, bytes int) callRecord {
		return callRecord{Time: localTime(t, when), Client: "cc", Server: server, Method: method, Name: name, Ms: 1, Status: status, Bytes: bytes}
	}
	writeDay(t, dir, "2026-06-03", call("2026-06-03 12:00", "db", "tools/call", "run_select", "ok", 9000)) // before the period
	writeDay(t, dir, "2026-06-08",
		call("2026-06-08 09:00", "db", "tools/call", "run_select", "ok", 400),
		call("2026-06-08 09:01", "db", "tools/call", "run_select", "cancelled", 5000),
		call("2026-06-08 09:02", "db", "tools/list", "", "ok", 7000))
	other := call("2026-06-09 10:00", "fs", "tools/call", "read", "tool error", 800)
	other.Client = "codex"
	writeDay(t, dir, "2026-06-09", other, call("2026-06-09 10:01", "fs", "tools/call", "read", "replayed", 6000))
	writeDay(t, dir, "2026-06-10",
		call("2026-06-10 10:00", "fs", "tools/call", "read", "ok", 400),
		call("2026-06-10 10:00", "db", "tools/call", "run_select", "ok", 400),
		call("2026-06-10 11:00", "db", "tools/call", "run_select", "ok", 100),
		call("2026-06-10 12:00", "db", "tools/call", "run_select", "ok", 50),
		call("2026-06-10 12:01", "db", "tools/call", "run_select", "ok", 20))

	o := overviewOf(t, &statsCache{}, dir, localTime(t, "2026-06-10 15:00"), "7d", "")
	var got []string
	for _, h := range o.Heaviest {
		got = append(got, fmt.Sprintf("%s/%s %s %d %s", h.Server, h.Tool, h.Client, h.Bytes, h.Time.Format("01-02 15:04")))
	}
	want := []string{"fs/read codex 800 06-09 10:00", "db/run_select cc 400 06-10 10:00", "fs/read cc 400 06-10 10:00", "db/run_select cc 400 06-08 09:00", "db/run_select cc 100 06-10 11:00"}
	if !slices.Equal(got, want) {
		t.Errorf("heaviest %q, want %q", got, want)
	}

	// The client filter narrows the ranking as it does the rest of the overview.
	o = overviewOf(t, &statsCache{}, dir, localTime(t, "2026-06-10 15:00"), "7d", "codex")
	if len(o.Heaviest) != 1 || o.Heaviest[0].Tool != "read" {
		t.Errorf("heaviest of codex %v", o.Heaviest)
	}

	// No call with a response: an empty list, not null.
	o = overviewOf(t, &statsCache{}, t.TempDir(), localTime(t, "2026-06-10 15:00"), "7d", "")
	if o.Heaviest == nil || o.Delivered == nil {
		t.Errorf("heaviest %v, delivered %v: want empty lists", o.Heaviest, o.Delivered)
	}
}

// The overview's share of the bytes delivered by tool: tools/call of the period only, the largest first (equal
// totals by server, then name), the first five; the total to take the share of is deliveredBytes, which leaves out the cancelled calls.
func TestAnalysisDeliveredByTool(t *testing.T) {
	dir := t.TempDir()
	call := func(when, server, method, name, status string, bytes int) callRecord {
		return callRecord{Time: localTime(t, when), Client: "cc", Server: server, Method: method, Name: name, Ms: 1, Status: status, Bytes: bytes}
	}
	writeDay(t, dir, "2026-06-03", call("2026-06-03 12:00", "db", "tools/call", "a", "ok", 9000)) // before the period
	writeDay(t, dir, "2026-06-09",
		call("2026-06-09 10:00", "db", "tools/call", "a", "ok", 300),
		call("2026-06-09 10:01", "db", "tools/call", "a", "ok", 200),
		call("2026-06-09 10:02", "fs", "tools/call", "b", "ok", 500),
		call("2026-06-09 10:03", "db", "tools/call", "c", "ok", 100),
		call("2026-06-09 10:04", "db", "tools/call", "d", "tool error", 50),
		call("2026-06-09 10:05", "db", "tools/call", "e", "ok", 40),
		call("2026-06-09 10:06", "db", "tools/call", "f", "ok", 30),
		// A cancelled call weighs nothing: not in the share, nor in its total.
		call("2026-06-09 10:07", "db", "tools/call", "e", "cancelled", 5000),
		// The same tool name on another server is an entry of its own.
		call("2026-06-09 10:07", "fs", "tools/call", "a", "ok", 60),
		call("2026-06-09 10:08", "db", "tools/list", "", "ok", 9999))

	o := overviewOf(t, &statsCache{}, dir, localTime(t, "2026-06-10 15:00"), "7d", "")
	var got []string
	for _, d := range o.Delivered {
		got = append(got, fmt.Sprintf("%s/%s %d", d.Server, d.Name, d.Bytes))
	}
	want := []string{"db/a 500", "fs/b 500", "db/c 100", "fs/a 60", "db/d 50"}
	if !slices.Equal(got, want) {
		t.Errorf("delivered %q, want %q", got, want)
	}
	if o.DeliveredBytes != 1280 {
		t.Errorf("deliveredBytes %d, want 1280 (the cancelled call leaves out)", o.DeliveredBytes)
	}
}
