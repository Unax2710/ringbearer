package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const defaultHistoryDays = 45

// shortcut: past 64 MB in a day, the day's further lines are dropped; raise it if a real day writes more.
const maxDaySize = 64 << 20

// shortcut: a tool list keeps its first 1024 names, each cut at 128 bytes; raise them if a real server has more.
const maxListedTools = 1024

// eventRecord is a day file line that is not a call: the relay's start, a server's start, crash, stop...,
// or its tool list (event "tools", names only: descriptions may be long and say too much). Never in the ring.
type eventRecord struct {
	Time    time.Time `json:"time"`
	Event   string    `json:"event"`
	Server  string    `json:"server,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	Tools   []string  `json:"tools,omitempty"`
	Bytes   int       `json:"bytes,omitempty"`
	Partial bool      `json:"partial,omitempty"`
}

// event writes a server's (or the relay's, server "") start, crash, stop... to the day file.
func (a *activityLog) event(server, kind, detail string) {
	e := &eventRecord{Time: time.Now(), Event: kind, Server: server, Detail: errorText(detail)}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queue(histLine{ev: e})
}

// toolList hands a server's tools/list result to writeFile, which reads the names: not on the child's read loop.
func (a *activityLog) toolList(server string, result json.RawMessage) {
	e := &eventRecord{Time: time.Now(), Event: "tools", Server: server}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queue(histLine{params: result, ev: e})
}

// clearHistory empties the dashboard's list and deletes the day files. The numbering goes on.
func (a *activityLog) clearHistory() error {
	a.mu.Lock()
	a.ring = [ringSize]callRecord{}
	clears, done := a.clears, a.done
	a.mu.Unlock() // not held while the disk works: add must never wait
	if clears == nil {
		return nil
	}
	reply := make(chan error, 1)
	select {
	case clears <- reply:
		return <-reply
	case <-done: // writeFile has ended (tests only)
		return nil
	}
}

// persist moves the single-file history of earlier versions to day files, reloads the newest calls, then
// appends each new call, event and tool list to the day file. The numbering goes on from the last recorded call.
func (a *activityLog) persist(dir string, days int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	migrate(dir)
	a.load(dir)
	a.lines, a.clears, a.done = make(chan histLine, 1024), make(chan chan error), make(chan struct{})
	go writeFile(a.lines, a.clears, a.done, newHistoryWriter(dir, days, historySalt(filepath.Join(dir, "calls.salt"))))
}

// dayFile returns the date of calls-YYYY-MM-DD.jsonl, and false for any other name: only these are ever deleted.
func dayFile(name string) (string, bool) {
	day, ok1 := strings.CutPrefix(name, "calls-")
	day, ok2 := strings.CutSuffix(day, ".jsonl")
	d, err := time.Parse(time.DateOnly, day)
	return day, ok1 && ok2 && err == nil && d.Format(time.DateOnly) == day
}

// dayFiles lists the day files in dir, oldest first (os.ReadDir sorts by name).
func dayFiles(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		if _, ok := dayFile(e.Name()); ok {
			names = append(names, e.Name())
		}
	}
	return names
}

// migrate moves calls.jsonl.1 and calls.jsonl of earlier versions into day files, by the date of each call:
// they are in seq order already. Only into an empty history: day files next to an old file mean a migration
// stopped half way, and copying again would count its calls twice.
func migrate(dir string) {
	old := []string{filepath.Join(dir, "calls.jsonl.1"), filepath.Join(dir, "calls.jsonl")} // older calls first
	_, err1 := os.Stat(old[0])
	_, err2 := os.Stat(old[1])
	if err1 != nil && err2 != nil {
		return
	}
	if len(dayFiles(dir)) > 0 {
		log.Printf("calls history: calls.jsonl left as is, the day files already hold the history")
		return
	}
	days := map[string][]byte{}
	for _, path := range old {
		b, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			log.Printf("calls history: %v (left as is)", err)
			return
		}
		for _, l := range bytes.Split(b, []byte("\n")) {
			var c callRecord
			if json.Unmarshal(l, &c) != nil || c.Seq == 0 {
				continue
			}
			d := c.Time.Local().Format(time.DateOnly)
			days[d] = append(append(days[d], '\n'), l...) // as written: argsHash included
		}
	}
	for d, b := range days {
		if err := os.WriteFile(filepath.Join(dir, "calls-"+d+".jsonl"), b, 0o600); err != nil {
			log.Printf("calls history: %v (calls.jsonl left as is)", err)
			return
		}
	}
	for _, path := range old {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("calls history: %v", err)
		}
	}
}

// load fills the ring from the newest day files, just enough of them for ringSize calls, read oldest first.
func (a *activityLog) load(dir string) {
	files := dayFiles(dir)
	var data [][]byte // newest first
	for i, n := len(files)-1, 0; i >= 0 && n < ringSize; i-- {
		b, err := os.ReadFile(filepath.Join(dir, files[i]))
		if err != nil {
			continue
		}
		data = append(data, b)
		n += bytes.Count(b, []byte(`{"seq":`)) // a call line starts with its seq: counted without decoding
	}
	for i := len(data) - 1; i >= 0; i-- {
		for _, l := range bytes.Split(data[i], []byte("\n")) {
			var c struct {
				callRecord
				Event string `json:"event"`
			}
			// Skipped: events and tool lists, empty lines, a line cut short, anything out of order,
			// and a number that would overflow seq.
			if json.Unmarshal(l, &c) != nil || c.Event != "" || c.Seq <= a.seq || c.Seq > 1<<53 {
				continue
			}
			c.ArgsHash = "" // file only: the dashboard never gets it
			a.seq = c.Seq
			a.ring[c.Seq%ringSize] = c.callRecord
		}
	}
}

// historyWriter appends to the day file. Only writeFile's goroutine uses it.
type historyWriter struct {
	dir    string
	days   int
	salt   []byte
	now    func() time.Time // tests move the date
	day    string           // date of f, YYYY-MM-DD
	f      *os.File         // nil until the day's first line
	size   int64
	full   bool                   // past maxDaySize: said once a day
	failed bool                   // a write failed: said once per failure, again after a recovery
	tools  map[string]eventRecord // last tool list per server
}

func newHistoryWriter(dir string, days int, salt []byte) *historyWriter {
	return &historyWriter{dir: dir, days: days, salt: salt, now: time.Now, tools: map[string]eventRecord{}}
}

// writeFile gets its channels as arguments: a test may reset a.lines (under a.mu) while it drains.
func writeFile(lines <-chan histLine, clears <-chan chan error, done chan struct{}, w *historyWriter) {
	defer close(done)
	defer w.close()
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	w.roll() // prunes at start
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				return
			}
			w.line(l)
		case reply := <-clears:
			reply <- w.clear(lines)
		case <-tick.C:
			w.roll() // a new day prunes even without a call
		}
	}
}

// line writes l to the file of the day it is written: the files keep the queue's order, the seq order.
func (w *historyWriter) line(l histLine) {
	w.roll()
	switch {
	case l.ev == nil:
		if l.params != nil {
			l.c.ArgsHash = argsHash(w.salt, l.params)
		}
		w.write(l.c)
	case l.ev.Event != "tools":
		w.write(l.ev)
	case w.remember(l):
		w.write(w.tools[l.ev.Server])
	}
}

// remember keeps the names of a server's tool list and reports whether the list changed.
func (w *historyWriter) remember(l histLine) bool {
	var r struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		NextCursor string `json:"nextCursor"`
	}
	json.Unmarshal(l.params, &r)
	t := *l.ev
	t.Bytes, t.Partial = len(l.params), r.NextCursor != ""
	for _, tool := range r.Tools[:min(len(r.Tools), maxListedTools)] {
		t.Tools = append(t.Tools, clip(tool.Name, 128))
	}
	if old, ok := w.tools[t.Server]; ok && old.Bytes == t.Bytes && old.Partial == t.Partial && slices.Equal(old.Tools, t.Tools) {
		return false
	}
	w.tools[t.Server] = t
	return true
}

// roll moves to a new day file when the date changes: the prune runs, and the known tool lists are written
// again (a server asleep for days sends no tools/list, and the prune must not take its only line).
func (w *historyWriter) roll() {
	day := w.now().Format(time.DateOnly)
	if day == w.day {
		return
	}
	w.close()
	w.day, w.size, w.full = day, 0, false
	w.prune()
	for _, server := range slices.Sorted(maps.Keys(w.tools)) {
		t := w.tools[server]
		t.Time = w.now()
		w.write(t)
	}
}

// prune deletes the day files older than days, today included in the count.
func (w *historyWriter) prune() {
	today, _ := time.Parse(time.DateOnly, w.day)
	oldest := today.AddDate(0, 0, 1-w.days).Format(time.DateOnly)
	for _, name := range dayFiles(w.dir) {
		if day, _ := dayFile(name); day < oldest {
			if err := os.Remove(filepath.Join(w.dir, name)); err != nil {
				log.Printf("calls history: %v", err)
			}
		}
	}
}

// clear drops the lines already queued, then deletes the day files (and an old calls.jsonl, which the next start
// would migrate back), never calls.salt. The file is closed first: Windows cannot delete an open file.
func (w *historyWriter) clear(lines <-chan histLine) error {
	for drained := false; !drained; {
		select {
		case l, ok := <-lines:
			drained = !ok
			if l.ev != nil && l.ev.Event == "tools" {
				w.remember(l) // the newest list is the one to write again
			}
		default:
			drained = true
		}
	}
	w.close()
	var errs []error
	for _, name := range append(dayFiles(w.dir), "calls.jsonl.1", "calls.jsonl") {
		if err := os.Remove(filepath.Join(w.dir, name)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	w.day = "" // roll starts today's file again, with the known tool lists
	w.roll()
	return errors.Join(errs...)
}

func (w *historyWriter) write(v any) {
	if w.f == nil {
		f, err := os.OpenFile(filepath.Join(w.dir, "calls-"+w.day+".jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			w.report(err)
			return
		}
		w.f = f
		if st, err := f.Stat(); err == nil {
			w.size = st.Size()
		}
	}
	// Newline first: a line cut short by a crash or a full disk ends there, and this one starts a clean one.
	b := append([]byte{'\n'}, mustJSON(v)...)
	if w.size+int64(len(b)) > maxDaySize {
		if !w.full {
			w.full = true
			log.Printf("calls history: %s is full, the rest of the day is not written (the dashboard still shows the calls)", w.f.Name())
		}
		return
	}
	n, err := w.f.Write(b)
	w.size += int64(n)
	w.report(err)
}

func (w *historyWriter) report(err error) {
	if err != nil && !w.failed {
		log.Printf("calls history: %v (the dashboard still shows the calls)", err)
	}
	w.failed = err != nil
}

func (w *historyWriter) close() {
	if w.f != nil {
		w.f.Close()
		w.f = nil
	}
}
