package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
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

// clearRequest asks writeFile to delete the day files. writeFile empties the ring at seq when it takes the request:
// the calls it wrote before are all up to seq, and a queued call past it stays.
type clearRequest struct {
	seq   int64
	reply chan error
}

// event writes a server's (or the relay's, server "") start, crash, stop... to the day file.
func (a *activityLog) event(server, kind, detail string) {
	e := &eventRecord{Time: time.Now(), Event: kind, Server: server, Detail: errorText(detail)}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queue(histLine{ev: e})
}

// toolList keeps a server's tools/list result for writeFile, which reads the names: not on the child's read loop.
// The queue gets a marker only: however slow the disk, one result per server is held, the newest.
func (a *activityLog) toolList(server string, result json.RawMessage) {
	e := &eventRecord{Time: time.Now(), Event: "tools", Server: server}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lines == nil {
		return
	}
	a.lists[server] = result
	if !a.queue(histLine{ev: e}) {
		delete(a.lists, server) // no marker would ever take it
	}
}

// takeList hands writeFile the result toolList keeps for server, once: nil when an earlier marker took it.
func (a *activityLog) takeList(server string) json.RawMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.lists[server]
	delete(a.lists, server)
	return r
}

// clearHistory empties the dashboard's list and deletes the day files. The numbering goes on.
// It returns the last seq cleared: the calls after it are kept, in the ring and in the new day file.
func (a *activityLog) clearHistory() (int64, error) {
	a.mu.Lock()
	clears, done := a.clears, a.done
	a.mu.Unlock() // not held while the disk works: add must never wait, and writeFile takes it
	if clears != nil {
		r := &clearRequest{reply: make(chan error, 1)}
		select {
		case clears <- r:
			err := <-r.reply // writeFile sets r.seq before it replies
			return r.seq, err
		case <-done: // writeFile has ended (tests only)
		}
	}
	return a.emptyRing(), nil
}

// emptyRing empties the dashboard's list and returns the last seq it had.
func (a *activityLog) emptyRing() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ring = [ringSize]callRecord{}
	return a.seq
}

// persist moves the single-file history of earlier versions to day files, reloads the newest calls, then
// appends each new call, event and tool list to the day file. The numbering goes on from the last recorded call.
func (a *activityLog) persist(dir string, days int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	last := migrate(dir)
	a.load(dir)
	a.seq = max(a.seq, last) // calls.jsonl kept after a failed move: its numbers are not given again
	a.lines, a.clears, a.done = make(chan histLine, 1024), make(chan *clearRequest), make(chan struct{})
	a.lists = map[string]json.RawMessage{}
	w := newHistoryWriter(dir, days, historySalt(filepath.Join(dir, "calls.salt")))
	w.a = a
	go writeFile(a.lines, a.clears, a.done, w)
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

// eachLine hands f the lines of path one by one, never the whole file. f must not keep the slice.
// A line past 1 MB is skipped: the longest a day file holds, a tool list, stays well under it.
func eachLine(path string, f func([]byte)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	r := bufio.NewReaderSize(file, 1<<20)
	long := false
	for {
		l, err := r.ReadSlice('\n')
		if !long && err != bufio.ErrBufferFull {
			f(bytes.TrimSuffix(l, []byte("\n")))
		}
		long = err == bufio.ErrBufferFull // the rest of the line follows
		switch {
		case err == io.EOF:
			return nil
		case err != nil && !long:
			return err
		}
	}
}

// migrate moves calls.jsonl.1 and calls.jsonl of earlier versions into day files, then deletes them, and returns
// their last seq. They are in seq order: a call goes to its own date, or to the previous call's when that is later
// (started before midnight, ended after a call started past it), so the day files keep the seq order.
// A start after a crash or a failed write runs it again: each day file gets only the calls it does not hold yet.
func migrate(dir string) int64 {
	old := []string{filepath.Join(dir, "calls.jsonl.1"), filepath.Join(dir, "calls.jsonl")} // older calls first
	_, err1 := os.Stat(old[0])
	_, err2 := os.Stat(old[1])
	if err1 != nil && err2 != nil {
		return 0
	}
	var (
		last int64
		day  string
		have map[int64]bool // the seqs day's file holds already
		buf  []byte         // day's calls to append
		err  error
	)
	file := func() string { return filepath.Join(dir, "calls-"+day+".jsonl") }
	flush := func() {
		if len(buf) > 0 && err == nil {
			err = appendFile(file(), buf)
		}
		buf = buf[:0]
	}
	for _, path := range old {
		e := eachLine(path, func(l []byte) {
			var c callRecord
			if json.Unmarshal(l, &c) != nil || c.Seq == 0 {
				return
			}
			last = max(last, c.Seq)
			if d := c.Time.Local().Format(time.DateOnly); d > day {
				flush()
				day = d
				var e error
				if have, e = daySeqs(file()); err == nil {
					err = e
				}
			}
			if !have[c.Seq] {
				buf = append(append(buf, '\n'), l...) // as written: argsHash included
			}
		})
		if e != nil && !os.IsNotExist(e) && err == nil {
			err = e
		}
	}
	flush()
	if err != nil {
		log.Printf("calls history: %v (calls.jsonl left as is, the next start goes on)", err)
		return last
	}
	for _, path := range old {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("calls history: %v", err)
		}
	}
	return last
}

// daySeqs returns the seqs of the calls a day file holds, none when it does not exist yet.
func daySeqs(path string) (map[int64]bool, error) {
	seqs := map[int64]bool{}
	err := eachLine(path, func(l []byte) {
		var c struct {
			Seq int64 `json:"seq"`
		}
		if json.Unmarshal(l, &c) == nil && c.Seq != 0 {
			seqs[c.Seq] = true
		}
	})
	if os.IsNotExist(err) {
		err = nil
	}
	return seqs, err
}

// appendFile appends b to path. A line cut short by a failure here ends where the next newline starts.
func appendFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}

// load fills the ring from the newest day files, just enough of them for ringSize calls, read oldest first.
// Line by line, twice: a day of events and tool lists may be large, and only its calls are kept.
func (a *activityLog) load(dir string) {
	files := dayFiles(dir)
	first, n := len(files), 0
	for first > 0 && n < ringSize {
		first--
		eachLine(filepath.Join(dir, files[first]), func(l []byte) {
			if bytes.HasPrefix(l, []byte(`{"seq":`)) { // a call line starts with its seq: counted without decoding
				n++
			}
		})
	}
	for _, name := range files[first:] {
		eachLine(filepath.Join(dir, name), func(l []byte) {
			var c struct {
				callRecord
				Event string `json:"event"`
			}
			// Skipped: events and tool lists, empty lines, a line cut short, anything out of order,
			// and a number that would overflow seq.
			if json.Unmarshal(l, &c) != nil || c.Event != "" || c.Seq <= a.seq || c.Seq > 1<<53 {
				return
			}
			c.ArgsHash = "" // file only: the dashboard never gets it
			a.seq = c.Seq
			a.ring[c.Seq%ringSize] = c.callRecord
		})
	}
}

// historyWriter appends to the day file. Only writeFile's goroutine uses it.
type historyWriter struct {
	dir     string
	days    int
	salt    []byte
	a       *activityLog     // the tool lists to take, the dropped flag to read
	now     func() time.Time // tests move the date
	day     string           // date of f, YYYY-MM-DD
	f       *os.File         // nil until the day's first line
	size    int64
	full    bool                   // past maxDaySize: said once a day
	failed  bool                   // a write failed: said once per failure, again after a recovery
	dropped bool                   // the queue overflowed: said once
	tools   map[string]eventRecord // last tool list per server
}

func newHistoryWriter(dir string, days int, salt []byte) *historyWriter {
	return &historyWriter{dir: dir, days: days, salt: salt, now: time.Now, tools: map[string]eventRecord{}}
}

// writeFile gets its channels as arguments: a test may reset a.lines (under a.mu) while it drains.
func writeFile(lines <-chan histLine, clears <-chan *clearRequest, done chan struct{}, w *historyWriter) {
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
			if !w.dropped && w.a.dropped.Load() { // said here: queue runs on the request path
				w.dropped = true
				log.Printf("calls history: the disk is too slow, some lines are missing from the day files (the dashboard still shows the calls)")
			}
		case r := <-clears:
			r.seq = w.a.emptyRing()
			r.reply <- w.clear(lines, r.seq)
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
	case w.note(l.ev):
		w.write(w.tools[l.ev.Server])
	case l.ev.Event != "tools":
		w.write(l.ev)
	}
}

// note keeps what the writer needs from an event: the names of a server's tool list, true when they changed,
// or a server's removal (its list is no longer written again).
func (w *historyWriter) note(e *eventRecord) bool {
	switch {
	case e.Event == "config" && e.Detail == "removed":
		delete(w.tools, e.Server)
		return false
	case e.Event != "tools":
		return false
	}
	raw := w.a.takeList(e.Server)
	if raw == nil { // an earlier marker wrote it
		return false
	}
	var r struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		NextCursor string `json:"nextCursor"`
	}
	json.Unmarshal(raw, &r)
	t := *e
	t.Bytes, t.Partial = len(raw), r.NextCursor != ""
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
	if day <= w.day { // a clock set back keeps the current file: the files stay in seq order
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

// clear drops the lines already queued up to seq, then deletes the day files (and an old calls.jsonl, which the
// next start would migrate back), never calls.salt. The file is closed first: Windows cannot delete an open file.
// A queued call past seq ended after the ring was emptied: the dashboard shows it, the new file gets it.
func (w *historyWriter) clear(lines <-chan histLine, seq int64) error {
	var kept []histLine
	for drained := false; !drained; {
		select {
		case l, ok := <-lines:
			switch {
			case !ok:
				drained = true
			case l.ev != nil:
				w.note(l.ev) // the newest list is the one to write again, a removed server's is not
			case l.c.Seq > seq:
				kept = append(kept, l)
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
	for _, l := range kept {
		w.line(l)
	}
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
