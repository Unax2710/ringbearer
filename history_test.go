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

// The single-file history of earlier versions moves to day files by the date of each call, the older file first,
// argsHash kept, and the numbering goes on. Never again once day files exist: a second copy would count calls twice.
func TestHistoryMigrate(t *testing.T) {
	dir := t.TempDir()
	day2 := time.Now()
	day1 := day2.AddDate(0, 0, -1)
	line := func(seq int64, at time.Time) string {
		return "\n" + string(mustJSON(callRecord{Seq: seq, Time: at, Method: "m", ArgsHash: "0123456789abcdef"}))
	}
	old := filepath.Join(dir, "calls.jsonl")
	os.WriteFile(old+".1", []byte(line(1, day1)+line(2, day1)), 0o600)
	os.WriteFile(old, []byte(line(3, day2)+"\n"+`{"seq":4,"meth`), 0o600) // cut short by a crash

	a := &activityLog{}
	a.persist(dir, defaultHistoryDays)
	if got, seq := a.since(0); len(got) != 3 || seq != 3 || got[0].Seq != 1 || got[0].ArgsHash != "" {
		t.Fatalf("after the migration: %+v, seq %d", got, seq)
	}
	a.add(callRecord{Method: "n"}, nil)
	stopWriting(a)
	if got := linesOf(t, dir, day1); got != "1 2" {
		t.Fatalf("first day: %s", got)
	}
	if got := linesOf(t, dir, day2); got != "3 4" {
		t.Fatalf("second day: %s", got)
	}
	if !strings.Contains(string(historyBytes(dir)), `"argsHash":"0123456789abcdef"`) {
		t.Fatal("argsHash lost in the migration")
	}
	for _, p := range []string{old, old + ".1"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s is still there: %v", p, err)
		}
	}

	os.WriteFile(old, []byte(line(9, day2)), 0o600)
	b := &activityLog{}
	b.persist(dir, defaultHistoryDays)
	stopWriting(b)
	if _, seq := b.since(0); seq != 4 {
		t.Fatalf("migrated again next to day files: seq %d", seq)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("calls.jsonl next to day files must be left as is: %v", err)
	}
}

// The ring comes from the newest day files only, just enough for ringSize calls, and never from an event line.
func TestHistoryLoadNewest(t *testing.T) {
	dir := t.TempDir()
	write := func(daysAgo int, from, to int64, extra string) {
		var b strings.Builder
		for seq := from; seq <= to; seq++ {
			b.WriteString("\n" + string(mustJSON(callRecord{Seq: seq, Method: "m"})))
			if seq%100 == 0 {
				b.WriteString("\n" + string(mustJSON(eventRecord{Event: "start", Server: "s"})))
			}
		}
		day := time.Now().AddDate(0, 0, -daysAgo).Format(time.DateOnly)
		os.WriteFile(filepath.Join(dir, "calls-"+day+".jsonl"), []byte(b.String()+extra), 0o600)
	}
	write(2, 5000, 5000, "") // never read: its seq would hide all the newer calls
	write(1, 1, 300, "")
	write(0, 301, 600, "\n"+`{"time":"2026-03-03T10:00:00Z","event":"crash","server":"s","seq":9999}`)
	var a activityLog
	a.persist(dir, defaultHistoryDays)
	stopWriting(&a)
	if got, seq := a.since(0); len(got) != ringSize || seq != 600 || got[0].Seq != 101 || got[len(got)-1].Seq != 600 {
		t.Fatalf("%d calls, seq %d", len(got), seq)
	}
}

// A tool list is written by name only, once per change, again at each new day and right after a clear.
func TestHistoryToolList(t *testing.T) {
	dir := t.TempDir()
	day1 := time.Now()
	now := day1
	w := newHistoryWriter(dir, defaultHistoryDays, nil)
	w.now = func() time.Time { return now }
	defer w.close()
	list := json.RawMessage(`{"tools":[{"name":"describe","description":"hunter2"},{"name":"run_select","inputSchema":{}}],"nextCursor":"2"}`)
	tools := histLine{params: list, ev: &eventRecord{Time: now, Event: "tools", Server: "db"}}
	w.line(tools)
	w.line(tools) // unchanged: not written again
	w.line(histLine{ev: &eventRecord{Time: now, Event: "start", Server: "db"}})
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
	if err := w.clear(nil); err != nil {
		t.Fatal(err)
	}
	if got := linesOf(t, dir, now); got != "tools" || len(dayFiles(dir)) != 1 {
		t.Fatalf("after a clear: %s, %v", got, dayFiles(dir))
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
	if err := a.clearHistory(); err != nil {
		t.Fatal(err)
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
}
