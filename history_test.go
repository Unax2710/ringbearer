package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// historyBytes returns the day files of dir end to end, oldest first.
func historyBytes(dir string) []byte {
	var b []byte
	for _, name := range dayFiles(dir) {
		f, _ := os.ReadFile(filepath.Join(dir, name))
		b = append(b, f...)
	}
	return b
}

// linesOf sums up the day file of day: the seq of each call, the event of each other line.
func linesOf(t *testing.T, dir string, day time.Time) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "calls-"+day.Format(time.DateOnly)+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		var e struct {
			Seq   int64
			Event string
		}
		if json.Unmarshal([]byte(l), &e) != nil {
			continue
		}
		if e.Event != "" {
			out = append(out, e.Event)
		} else {
			out = append(out, strconv.FormatInt(e.Seq, 10))
		}
	}
	return strings.Join(out, " ")
}

// The day file is the writer's date when it writes, not the call's: a new date starts a new file,
// and the seq order holds within and across the files.
func TestHistoryDailyFiles(t *testing.T) {
	dir := t.TempDir()
	day1 := time.Now().AddDate(0, 0, -1)
	now := day1
	w := newHistoryWriter(dir, defaultHistoryDays, nil)
	w.now = func() time.Time { return now }
	call := func(seq int64) { w.line(histLine{c: callRecord{Seq: seq, Time: day1, Method: "m"}}) }
	call(1)
	call(2)
	now = now.AddDate(0, 0, 1)
	call(3) // started the day before, ended after 2
	call(4)
	w.close()
	if got := linesOf(t, dir, day1); got != "1 2" {
		t.Fatalf("first day: %s", got)
	}
	if got := linesOf(t, dir, now); got != "3 4" {
		t.Fatalf("second day: %s", got)
	}
	var a activityLog
	a.persist(dir, defaultHistoryDays)
	stopWriting(&a)
	if got, seq := a.since(0); len(got) != 4 || seq != 4 || got[0].Seq != 1 || got[3].Seq != 4 {
		t.Fatalf("reloaded: %+v, seq %d", got, seq)
	}
}

// At a new date, the day files past the kept days go; any other name, and the recent days, stay.
func TestHistoryPrune(t *testing.T) {
	dir := t.TempDir()
	keep := []string{"calls-2026-03-08.jsonl", "calls-2026-03-10.jsonl", "calls-2026-03-11.jsonl", "calls.salt", "calls.jsonl",
		"relay.log", "calls-2026-03-01.jsonl.bak", "old-calls-2026-03-01.jsonl", "calls-2026-3-01.jsonl", "calls-2026-02-30.jsonl"}
	gone := []string{"calls-2026-03-07.jsonl", "calls-2025-12-31.jsonl"}
	for _, name := range append(slices.Clone(keep), gone...) {
		os.WriteFile(filepath.Join(dir, name), nil, 0o600)
	}
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.Local)
	w := newHistoryWriter(dir, 3, nil)
	w.now = func() time.Time { return now }
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	w.roll()
	for _, name := range keep {
		if !exists(name) {
			t.Errorf("%s was deleted", name)
		}
	}
	for _, name := range gone {
		if exists(name) {
			t.Errorf("%s is past 3 days", name)
		}
	}
	now = now.AddDate(0, 0, 1)
	w.roll()
	if exists("calls-2026-03-08.jsonl") || !exists("calls-2026-03-10.jsonl") {
		t.Error("the prune at the next date")
	}
}

// The single-file history of earlier versions moves to day files, the older file first, argsHash kept, and the
// numbering goes on. A call that started before midnight and ended after one started past it goes to the later
// day: the day files keep the seq order.
func TestHistoryMigrate(t *testing.T) {
	dir := t.TempDir()
	day2 := time.Now()
	day1 := day2.AddDate(0, 0, -1)
	midnight := time.Date(day2.Year(), day2.Month(), day2.Day(), 0, 0, 0, 0, time.Local)
	line := func(seq int64, at time.Time) string {
		return "\n" + string(mustJSON(callRecord{Seq: seq, Time: at, Method: "m", ArgsHash: "0123456789abcdef"}))
	}
	old := filepath.Join(dir, "calls.jsonl")
	gone := func() {
		t.Helper()
		for _, p := range []string{old, old + ".1"} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatalf("%s is still there: %v", p, err)
			}
		}
	}
	os.WriteFile(old+".1", []byte(line(1, day1)+line(2, midnight.Add(time.Second))), 0o600)
	os.WriteFile(old, []byte(line(3, midnight.Add(-time.Minute))+line(4, day2)+"\n"+`{"seq":5,"meth`), 0o600) // cut short by a crash

	a := &activityLog{}
	a.persist(dir, defaultHistoryDays)
	got, seq := a.since(0)
	if len(got) != 4 || seq != 4 || got[0].ArgsHash != "" {
		t.Fatalf("after the migration: %+v, seq %d", got, seq)
	}
	for i, c := range got {
		if c.Seq != int64(i+1) {
			t.Fatalf("seq order after the migration: %+v", got)
		}
	}
	a.add(callRecord{Method: "n"}, nil)
	stopWriting(a)
	if got := linesOf(t, dir, day1); got != "1" {
		t.Fatalf("first day: %s", got)
	}
	if got := linesOf(t, dir, day2); got != "2 3 4 5" {
		t.Fatalf("second day: %s", got)
	}
	if !strings.Contains(string(historyBytes(dir)), `"argsHash":"0123456789abcdef"`) {
		t.Fatal("argsHash lost in the migration")
	}
	gone()

	// A start after a migration stopped half way: the day files hold some of the calls, the last one cut short.
	// Only the missing calls are copied, and the old files go.
	dir = t.TempDir()
	old = filepath.Join(dir, "calls.jsonl")
	os.WriteFile(old+".1", []byte(line(1, day1)+line(2, day1)), 0o600)
	os.WriteFile(old, []byte(line(3, day2)+line(4, day2)), 0o600)
	os.WriteFile(filepath.Join(dir, "calls-"+day1.Format(time.DateOnly)+".jsonl"), []byte(line(1, day1)+line(2, day1)), 0o600)
	os.WriteFile(filepath.Join(dir, "calls-"+day2.Format(time.DateOnly)+".jsonl"), []byte(line(3, day2)+"\n"+`{"seq":4,"me`), 0o600)
	b := &activityLog{}
	b.persist(dir, defaultHistoryDays)
	stopWriting(b)
	if got, seq := b.since(0); len(got) != 4 || seq != 4 {
		t.Fatalf("after the second run: %+v, seq %d", got, seq)
	}
	if got := linesOf(t, dir, day1); got != "1 2" {
		t.Fatalf("first day, second run: %s", got)
	}
	if got := linesOf(t, dir, day2); got != "3 4" {
		t.Fatalf("second day, second run: %s", got)
	}
	gone()
}

// The ring gets the newest ringSize calls whatever the order of the lines and of the files, never an event line.
func TestHistoryLoadNewest(t *testing.T) {
	dir := t.TempDir()
	write := func(daysAgo int, extra string, seqs ...int64) {
		var b strings.Builder
		for _, seq := range seqs {
			b.WriteString("\n" + string(mustJSON(callRecord{Seq: seq, Method: "m"})))
			if seq%100 == 0 {
				b.WriteString("\n" + string(mustJSON(eventRecord{Event: "start", Server: "s"})))
			}
		}
		day := time.Now().AddDate(0, 0, -daysAgo).Format(time.DateOnly)
		os.WriteFile(filepath.Join(dir, "calls-"+day+".jsonl"), []byte(b.String()+extra), 0o600)
	}
	span := func(from, to int64) []int64 {
		var s []int64
		for seq := from; seq <= to; seq++ {
			s = append(s, seq)
		}
		return s
	}
	write(2, "", 600) // the highest seq in an older file: written after the clock was set back
	write(1, "", span(1, 300)...)
	// Out of order, as a resumed migration leaves them, and 300 twice.
	write(0, "\n"+`{"time":"2026-03-03T10:00:00Z","event":"crash","server":"s","seq":9999}`, append(span(301, 596), 599, 597, 598, 300)...)
	var a activityLog
	a.persist(dir, defaultHistoryDays)
	stopWriting(&a)
	got, seq := a.since(0)
	if len(got) != ringSize || seq != 600 {
		t.Fatalf("%d calls, seq %d", len(got), seq)
	}
	for i, c := range got {
		if c.Seq != int64(101+i) {
			t.Fatalf("call %d is seq %d", i, c.Seq)
		}
	}
}

// A day file dated after the clock (the clock was set back): each new start goes on writing in it, never in an
// earlier day's file, so the next start finds the highest seq and never gives it again.
func TestHistoryClockBack(t *testing.T) {
	dir := t.TempDir()
	later := time.Now().AddDate(0, 0, 2) // two days: midnight during the test cannot make it today
	os.WriteFile(filepath.Join(dir, "calls-"+later.Format(time.DateOnly)+".jsonl"), []byte("\n"+string(mustJSON(callRecord{Seq: 1, Method: "m"}))), 0o600)
	for want := int64(2); want <= 3; want++ {
		a := &activityLog{}
		a.persist(dir, defaultHistoryDays)
		a.add(callRecord{Method: "m"}, nil)
		stopWriting(a)
		if got, seq := a.since(0); len(got) != int(want) || seq != want {
			t.Fatalf("start %d: %+v, seq %d", want-1, got, seq)
		}
	}
	if got := linesOf(t, dir, later); got != "1 2 3" || len(dayFiles(dir)) != 1 {
		t.Fatalf("the newest day file: %s, %v", got, dayFiles(dir))
	}
}

// A tool list is written by name only, once per change, again at each new day and right after a clear, and no
// more once its server is removed; a server added again keeps the list it sends after.
func TestHistoryToolList(t *testing.T) {
	dir := t.TempDir()
	day1 := time.Now()
	now := day1
	a := &activityLog{lines: make(chan histLine, 1024)}
	w := newHistoryWriter(dir, defaultHistoryDays, nil)
	w.now, w.a = func() time.Time { return now }, a
	defer w.close()
	flush := func() {
		t.Helper()
		for len(a.lines) > 0 {
			w.line(<-a.lines)
		}
	}
	list := json.RawMessage(`{"tools":[{"name":"describe","description":"hunter2"},{"name":"run_select","inputSchema":{}}],"nextCursor":"2"}`)
	_, names, partial := parseToolList(list)
	send := func(server string) { a.toolList(server, names, len(list), partial) }
	send("db")
	send("db") // unchanged: not written again
	a.event("db", "start", "")
	flush()
	now = now.AddDate(0, 0, 1)
	w.line(histLine{c: callRecord{Seq: 1}})
	if got := linesOf(t, dir, day1); got != "tools start" {
		t.Fatalf("first day: %s", got)
	}
	if got := linesOf(t, dir, now); got != "tools 1" {
		t.Fatalf("the list again at the new day: %s", got)
	}
	raw := string(historyBytes(dir))
	if strings.Contains(raw, "hunter2") || strings.Contains(raw, "inputSchema") {
		t.Fatalf("more than the names: %s", raw)
	}
	var e eventRecord
	json.Unmarshal([]byte(strings.Split(raw, "\n")[1]), &e)
	if e.Server != "db" || !slices.Equal(e.Tools, []string{"describe", "run_select"}) || e.Bytes != len(list) || !e.Partial {
		t.Fatalf("tool list: %+v", e)
	}
	if err := w.clear(nil, 0); err != nil {
		t.Fatal(err)
	}
	if got := linesOf(t, dir, now); got != "tools" || len(dayFiles(dir)) != 1 {
		t.Fatalf("after a clear: %s, %v", got, dayFiles(dir))
	}

	// Servers added, listed and removed leave nothing behind, and no list at the next day.
	for _, s := range []string{"db", "s1", "s2", "s3"} {
		a.event(s, "config", "added")
		send(s)
		a.event(s, "config", "removed")
	}
	flush()
	if len(w.tools) != 0 {
		t.Fatalf("removed servers kept: %v", w.tools)
	}
	now = now.AddDate(0, 0, 1)
	w.line(histLine{c: callRecord{Seq: 2}})
	if got := linesOf(t, dir, now); got != "2" {
		t.Fatalf("the day after the removals: %s", got)
	}

	// Removed then added again before the writer runs: the list sent after the new add is kept.
	send("db")
	a.event("db", "config", "removed")
	a.event("db", "config", "added")
	send("db")
	flush()
	now = now.AddDate(0, 0, 1)
	w.line(histLine{c: callRecord{Seq: 3}})
	if got := linesOf(t, dir, now); got != "tools 3" {
		t.Fatalf("the day after the server came back: %s", got)
	}

	// The bounds of the names, set where the result is read.
	var many strings.Builder
	many.WriteString(`{"tools":[{"name":"` + strings.Repeat("x", 200) + `"}`)
	for range maxListedTools {
		many.WriteString(`,{"name":"t"}`)
	}
	many.WriteString(`]}`)
	if _, names, partial := parseToolList(json.RawMessage(many.String())); len(names) != maxListedTools || len(names[0]) != 128 || partial {
		t.Fatalf("%d names, the first %d bytes, partial %v", len(names), len(names[0]), partial)
	}
}

// Clearing deletes the day files, never the salt or another file; the dashboard's list empties,
// the numbering goes on, and the next call is written.
func TestHistoryClear(t *testing.T) {
	dir := t.TempDir()
	a := &activityLog{}
	a.persist(dir, defaultHistoryDays)
	a.add(callRecord{Method: "a"}, nil)
	a.add(callRecord{Method: "b"}, nil)
	a.event("s", "start", "")
	os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o600)
	if seq, err := a.clearHistory(); err != nil || seq != 2 {
		t.Fatalf("clear: seq %d, %v", seq, err)
	}
	if got, seq := a.since(0); len(got) != 0 || seq != 2 {
		t.Fatalf("ring after a clear: %+v, seq %d", got, seq)
	}
	if files := dayFiles(dir); len(files) != 0 {
		t.Fatalf("day files after a clear: %v", files)
	}
	a.add(callRecord{Method: "c"}, nil)
	stopWriting(a)
	if got, _ := a.since(0); len(got) != 1 || got[0].Seq != 3 {
		t.Fatalf("the next call: %+v", got)
	}
	var c callRecord
	if raw := historyBytes(dir); json.Unmarshal(raw, &c) != nil || c.Seq != 3 || c.Method != "c" {
		t.Fatalf("written after the clear: %s", raw)
	}
	for _, name := range []string{"calls.salt", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// Lines queued when the writer clears: the calls the ring had go, a later one is written in the new file,
	// and so is the queued tool list. A line queued during the clear is not part of it: it waits in the queue.
	q := &activityLog{lines: make(chan histLine, 5)}
	for range 3 {
		q.add(callRecord{Method: "m"}, nil)
	}
	q.toolList("s", []string{"t"}, 24, false)
	q.event("s", "start", "") // the queue is full
	lines := q.lines
	go func() { lines <- histLine{c: callRecord{Seq: 4}} }() // waits until the clear takes a line
	now := time.Now()
	w := newHistoryWriter(dir, defaultHistoryDays, nil)
	w.now, w.a = func() time.Time { return now }, q
	defer w.close()
	if err := w.clear(lines, 2); err != nil { // the ring was emptied after call 2
		t.Fatal(err)
	}
	if got := linesOf(t, dir, now); got != "tools 3" || len(dayFiles(dir)) != 1 {
		t.Fatalf("a clear at seq 2: %s", got)
	}
	select {
	case l := <-lines:
		w.line(l)
	case <-time.After(time.Minute): // a guard against a hang, not a wait
		t.Fatal("the line sent during the clear is lost")
	}
	if got := linesOf(t, dir, now); got != "tools 3 4" {
		t.Fatalf("after the clear: %s", got)
	}
}
