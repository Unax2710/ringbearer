package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// shortcut: past 2 million calls, newest day first, the older days are left out (truncated); raise it, or count
// without keeping the lines, if a real history holds more.
const maxStatLines = 2_000_000

// shortcut: a day keeps its last 1000 markers; raise it if a real server crashes more often and the chart misses some.
const maxDayEvents = 1000

// maxEvents bounds the markers of an answer: a server crashing in a loop would cover the chart.
const maxEvents = 200

const (
	maxErrors   = 20
	maxHeaviest = 5
)

// statuses are the call statuses as written: a statLine keeps the index.
var statuses = []string{"ok", "error", "tool error", "cancelled", "replayed"}

const (
	statusOK uint8 = iota
	statusError
	statusToolError
	statusCancelled
	statusReplayed
)

// markers are the events the charts mark: what explains a change in the calls.
var markers = []string{"relay start", "crash", "hung", "restart", "config"}

// statsCache keeps the day files read, by path: a finished day is read once, not at each opening of the tab.
// Its own lock: activity.mu is on the request path.
type statsCache struct {
	mu    sync.Mutex
	files map[string]*statDay
	reads int
}

var stats statsCache

// statDay is what the analysis keeps of a day file. Never changed once read: an answer reads it without the lock.
// Its lines point into keys and texts: a day repeats a few names over thousands of lines.
type statDay struct {
	day    string
	size   int64
	mod    time.Time
	first  int64
	lines  []statLine
	keys   []statKey
	texts  []statText
	events []eventRecord
	lists  []eventRecord // the newest tool list of each server, by time
	opts   []statOpt     // what the response rules did: up to two per JSON tool response, counted as lines in maxStatLines
}

// statLine is a call, small: the cache holds up to maxStatLines of them. at is in Unix ns, hash 0 when none, wake the
// ms waited for the child this call woke. Largest fields first: no padding between them, 40 bytes.
type statLine struct {
	at     int64
	hash   uint64
	ms     float32
	bytes  int32
	key    int32
	text   int32 // index in statDay.texts: error text and intent
	wake   float32
	status uint8
	cached bool
}

type statKey struct {
	client, server, method, name string
}

// statText is a call's error text and intent, interned as a pair: a statLine keeps one index for both.
type statText struct {
	err, intent string
}

// dayLine is what the analysis reads of a day file line: a call or an event, a tool list included.
type dayLine struct {
	Seq       int64     `json:"seq"`
	Time      time.Time `json:"time"`
	Client    string    `json:"client"`
	Server    string    `json:"server"`
	Method    string    `json:"method"`
	Name      string    `json:"name"`
	Ms        float64   `json:"ms"`
	Status    string    `json:"status"`
	Bytes     int       `json:"bytes"`
	ErrorText string    `json:"errorText"`
	Intent    string    `json:"intent"`
	ArgsHash  string    `json:"argsHash"`
	Cached    bool      `json:"cached"`
	WakeMs    float64   `json:"wakeMs"`
	Event     string    `json:"event"`
	Detail    string    `json:"detail"`
	Tools     []string  `json:"tools"`
	Partial   bool      `json:"partial"`
	// The response rules' counts of a tools/call (optimize.go).
	Opt []optCount `json:"opt"`
}

// days returns the day files' content, oldest first: from the cache for a finished day the same size and time as when
// read, read again otherwise (today's grows). Newest first up to maxStatLines: truncated when a day from oldest on is
// left out. A file deleted meanwhile (prune, clear) is left out, and leaves the cache. Files after newest ("" for none)
// are not read: a range in the past would spend the line budget on the days after it.
func (c *statsCache) days(dir string, now time.Time, oldest, newest string) ([]*statDay, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	today := now.Format(time.DateOnly)
	kept := map[string]*statDay{}
	var days []*statDay
	lines, truncated := 0, false
	for _, name := range slices.Backward(dayFiles(dir)) {
		day, _ := dayFile(name)
		if newest != "" && day > newest {
			continue
		}
		if lines >= maxStatLines {
			truncated = truncated || day >= oldest
			continue
		}
		path := filepath.Join(dir, name)
		st, err := os.Stat(path) // before the read: a line added meanwhile changes the size, and the next answer reads it
		if err != nil {
			continue
		}
		d := c.files[path]
		if d == nil || day >= today || d.size != st.Size() || !d.mod.Equal(st.ModTime()) {
			if d, err = c.read(path); err != nil {
				continue
			}
			d.day, d.size, d.mod = day, st.Size(), st.ModTime()
		}
		kept[path] = d
		days = append(days, d)
		lines += len(d.lines) + len(d.opts)
	}
	c.files = kept
	slices.Reverse(days)
	return days, truncated
}

// read reads a day file whole, closed before the decoding: Windows cannot delete an open file, and a clear or the
// prune may meanwhile. The writer stops a day file at maxDaySize (64 MB), the most this holds in memory.
func (c *statsCache) read(path string) (*statDay, error) {
	c.reads++
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d := &statDay{texts: []statText{{}}}
	keys := map[statKey]int32{}
	texts := map[statText]int32{{}: 0}
	for b := range bytes.Lines(data) {
		b = bytes.TrimSuffix(b, []byte("\n"))
		var l dayLine
		switch {
		case len(b) == 0:
		case json.Unmarshal(b, &l) != nil: // cut short by a crash
		case l.Event == "tools":
			e := eventRecord{Time: l.Time, Event: l.Event, Server: l.Server, Tools: l.Tools, Bytes: l.Bytes, Partial: l.Partial}
			i := slices.IndexFunc(d.lists, func(p eventRecord) bool { return p.Server == l.Server })
			if i < 0 {
				d.lists = append(d.lists, e)
			} else if !e.Time.Before(d.lists[i].Time) {
				d.lists[i] = e
			}
		case l.Event != "":
			if slices.Contains(markers, l.Event) {
				d.events = append(d.events, eventRecord{Time: l.Time, Event: l.Event, Server: l.Server, Detail: l.Detail})
			}
		case l.Seq > 0:
			d.add(&l, keys, texts)
		}
	}
	d.events = d.events[max(0, len(d.events)-maxDayEvents):]
	return d, nil
}

func (d *statDay) add(l *dayLine, keys map[statKey]int32, texts map[statText]int32) {
	s := statLine{at: l.Time.UnixNano(), ms: float32(l.Ms), bytes: int32(min(l.Bytes, math.MaxInt32)), status: statusOf(l.Status)}
	s.wake, s.cached = float32(l.WakeMs), l.Cached
	s.key = intern(statKey{l.Client, l.Server, l.Method, l.Name}, &d.keys, keys)
	s.text = intern(statText{l.ErrorText, l.Intent}, &d.texts, texts)
	s.hash, _ = strconv.ParseUint(l.ArgsHash, 16, 64)
	if d.first == 0 || s.at < d.first {
		d.first = s.at
	}
	d.lines = append(d.lines, s)
	for _, o := range l.Opt {
		if r := slices.Index(optRules, o.Rule); r >= 0 {
			d.opts = append(d.opts, statOpt{at: s.at, before: int64(o.Before), after: int64(o.After), key: s.key, rule: uint8(r), applied: o.Applied})
		}
	}
}

// intern returns the index of v in list, adding it the first time.
func intern[T comparable](v T, list *[]T, index map[T]int32) int32 {
	i, ok := index[v]
	if !ok {
		i = int32(len(*list))
		*list = append(*list, v)
		index[v] = i
	}
	return i
}

// statusOf returns the index of s in statuses. Only the relay writes the files: an unknown status counts as ok.
func statusOf(s string) uint8 {
	if i := slices.Index(statuses, s); i > 0 {
		return uint8(i)
	}
	return statusOK
}

func (l *statLine) failed() bool { return l.status == statusError || l.status == statusToolError }

// statWindow is a period and its buckets: hours for 24h, local calendar days otherwise (a DST day lasts 23 or 25 hours).
// Times in Unix ns; prev starts the previous period, as long, which ends at from.
type statWindow struct {
	period, bucket string
	last           string
	starts         []int64
	from, to, prev int64
}

func newWindow(period string, now time.Time) (statWindow, error) {
	w := statWindow{period: period, bucket: "day", to: now.UnixNano()}
	n := 0
	switch period {
	case "24h":
		w.bucket, n = "hour", 24
	case "7d":
		n = 7
	case "30d":
		n = 30
	case "45d":
		n = 45
	default:
		return w, fmt.Errorf("period must be 24h, 7d, 30d or 45d, not %q", period)
	}
	start := func(i int) time.Time {
		return time.Date(now.Year(), now.Month(), now.Day()+i-(n-1), 0, 0, 0, 0, time.Local)
	}
	if w.bucket == "hour" {
		h := now.Add(-23 * time.Hour) // from its local fields, not Truncate: some zones are half an hour off
		h = time.Date(h.Year(), h.Month(), h.Day(), h.Hour(), 0, 0, 0, time.Local)
		start = func(i int) time.Time { return h.Add(time.Duration(i) * time.Hour) }
	}
	for i := range n {
		w.starts = append(w.starts, start(i).UnixNano())
	}
	w.from = w.starts[0]
	w.prev = w.from - (w.to - w.from)
	return w, nil
}

// shortcut: a range spans at most 1000 days, far past the history kept by default; raise it if a longer one is kept.
const maxRangeDays = 1000

// rangeWindow is the window of the local days from to to, both included, cut at now: two of them make a comparison.
func rangeWindow(from, to string, now time.Time) (statWindow, error) {
	if from == "" || to == "" {
		return statWindow{}, errors.New("from and to are both required")
	}
	f, err := parseDay("from", from)
	if err != nil {
		return statWindow{}, err
	}
	t, err := parseDay("to", to)
	if err != nil {
		return statWindow{}, err
	}
	switch {
	case f.After(t):
		return statWindow{}, fmt.Errorf("from %s is after to %s", from, to)
	case f.After(now):
		return statWindow{}, fmt.Errorf("from %s is after today", from)
	case !t.Before(f.AddDate(0, 0, maxRangeDays)):
		return statWindow{}, fmt.Errorf("a range spans at most %d days", maxRangeDays)
	}
	end := t.AddDate(0, 0, 1)
	w := statWindow{period: "range", bucket: "day"}
	if end.After(now) {
		end = now
	} else {
		w.last = end.Format(time.DateOnly) // a call started on the last day before midnight is written in the next day's file
	}
	w.to = end.UnixNano()
	for i := 0; ; i++ {
		s := time.Date(f.Year(), f.Month(), f.Day()+i, 0, 0, 0, 0, time.Local)
		if i > 0 && !s.Before(end) { // the from day keeps its bucket even when now is its midnight sharp
			break
		}
		w.starts = append(w.starts, s.UnixNano())
	}
	w.from = w.starts[0]
	w.prev = w.from - (w.to - w.from)
	return w, nil
}

// parseDay reads a local date. Before 1970 is refused: no relay wrote then, and Unix ns hold no date before 1678.
func parseDay(name, s string) (time.Time, error) {
	d, err := time.ParseInLocation(time.DateOnly, s, time.Local)
	if err != nil || d.Year() < 1970 {
		return d, fmt.Errorf("%s must be a date from 1970 on as 2006-01-02, not %q", name, s)
	}
	return d, nil
}

// oldest is the first day file that may hold a call of the previous period: one started before midnight is written
// in the next day's file.
func (w *statWindow) oldest() string {
	return time.Unix(0, w.prev).AddDate(0, 0, -1).Format(time.DateOnly)
}

func (w *statWindow) in(at int64) bool { return at >= w.from && at < w.to }

// index returns the bucket of at, a time within the period.
func (w *statWindow) index(at int64) int {
	i, found := slices.BinarySearch(w.starts, at)
	if !found {
		i--
	}
	return i
}

// events returns the period's markers (with server set, its own and the relay's starts), the newest maxEvents,
// oldest first. The client filter does not apply: a crash explains the calls of every client.
func (w *statWindow) events(days []*statDay, server string) []eventRecord {
	out := []eventRecord{}
	for _, d := range days {
		for _, e := range d.events {
			if w.in(e.Time.UnixNano()) && (server == "" || e.Server == server || e.Event == "relay start") {
				out = append(out, e)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b eventRecord) int { return a.Time.Compare(b.Time) })
	return out[max(0, len(out)-maxEvents):]
}

// statTotals counts calls. A replayed call is apart: the client's call has its own line. Initialize and notifications
// are not requests, the base of the error rate, as in the dashboard's Activity. Bytes counts every response;
// CallBytes and ListBytes keep tools/call apart from tools/list: the model reads a tool list once per turn, not per call.
type statTotals struct {
	Calls     int   `json:"calls"`
	Requests  int   `json:"requests"`
	Errors    int   `json:"errors"`
	Bytes     int64 `json:"bytes"`
	CallBytes int64 `json:"callBytes"`
	ListBytes int64 `json:"listBytes"`
	Replayed  int   `json:"replayed"`
}

func (t *statTotals) add(l *statLine, method string) {
	if l.status == statusReplayed {
		t.Replayed++
		return
	}
	t.Calls++
	if method != "initialize" && !strings.HasPrefix(method, "notifications/") {
		t.Requests++
	}
	if l.failed() {
		t.Errors++
	}
	t.Bytes += int64(l.bytes)
	switch method {
	case "tools/call":
		t.CallBytes += int64(l.bytes)
	case "tools/list":
		t.ListBytes += int64(l.bytes)
	}
}

type statBucket struct {
	Start time.Time `json:"start"`
	statTotals
}

// statsHead is what both answers start with.
type statsHead struct {
	Period    string        `json:"period"`
	Bucket    string        `json:"bucket"`
	From      time.Time     `json:"from"`
	To        time.Time     `json:"to"`
	Truncated bool          `json:"truncated"`
	Totals    statTotals    `json:"totals"`
	Buckets   []statBucket  `json:"buckets"`
	Events    []eventRecord `json:"events"`
}

func (w *statWindow) head(days []*statDay, truncated bool, server string) statsHead {
	h := statsHead{Period: w.period, Bucket: w.bucket, From: time.Unix(0, w.from), To: time.Unix(0, w.to), Truncated: truncated}
	for _, s := range w.starts {
		h.Buckets = append(h.Buckets, statBucket{Start: time.Unix(0, s)})
	}
	h.Events = w.events(days, server)
	return h
}

// add counts l in the totals and in its bucket.
func (h *statsHead) add(w *statWindow, l *statLine, method string) {
	h.Totals.add(l, method)
	h.Buckets[w.index(l.at)].add(l, method)
}

type toolKey struct{ server, method, name string }

// toolStats is a row of the tools table. Durations leave out the cancelled calls (the client's wait, not the
// tool's), sizes the calls without a response. Sizes are of tools/call only: what the model reads of a call.
type toolStats struct {
	Server   string  `json:"server"`
	Method   string  `json:"method"`
	Name     string  `json:"name"`
	Calls    int     `json:"calls"`
	Requests int     `json:"requests"`
	Errors   int     `json:"errors"`
	Replayed int     `json:"replayed"`
	P50Ms    float64 `json:"p50Ms"`
	P90Ms    float64 `json:"p90Ms"`
	AvgBytes int64   `json:"avgBytes"`
	MaxBytes int32   `json:"maxBytes"`

	t         statTotals
	ms        []float32
	sized     int64
	delivered int64 // bytes of the answered tools/call: what Heaviest ranks, without the cancelled and replayed
}

func (s *toolStats) add(l *statLine, method string) {
	s.t.add(l, method)
	if l.status == statusReplayed {
		return
	}
	if l.status != statusCancelled {
		s.ms = append(s.ms, l.ms)
	}
	if l.bytes > 0 && method == "tools/call" {
		s.sized++
		s.MaxBytes = max(s.MaxBytes, l.bytes)
	}
}

// done turns the counts into the row's figures.
func (s *toolStats) done() {
	s.Calls, s.Requests, s.Errors, s.Replayed = s.t.Calls, s.t.Requests, s.t.Errors, s.t.Replayed
	slices.Sort(s.ms)
	s.P50Ms, s.P90Ms = rank(s.ms, 50), rank(s.ms, 90)
	if s.sized > 0 {
		s.AvgBytes = int64(math.Round(float64(s.t.CallBytes) / float64(s.sized)))
	}
}

// rank returns the nearest-rank percentile p of v, sorted: v[ceil(p% of n) - 1], 0 when v is empty.
// In integers: p% of n is exact there, a float product need not be, and its ceiling would take the next rank.
func rank(v []float32, p int) float64 {
	if len(v) == 0 {
		return 0
	}
	return msOf(v[(p*len(v)+99)/100-1])
}

// msOf rounds to the µs the duration was written with: float32 would print 850.2 as 850.2000122.
func msOf(ms float32) float64 { return math.Round(float64(ms)*1000) / 1000 }

type serverCalls struct {
	Server string `json:"server"`
	Calls  int    `json:"calls"`
}

// overview is the Analysis tab's overview and tools table.
type overview struct {
	statsHead
	First   time.Time     `json:"first,omitzero"`
	Covered bool          `json:"covered"`
	Clients []string      `json:"clients"`
	Prev    *statTotals   `json:"prev,omitempty"`
	Servers []serverCalls `json:"servers"`
	Tools   []*toolStats  `json:"tools"`
	// Heaviest and Delivered are of tools/call only (tools/list is counted apart), without the cancelled and replayed calls.
	Heaviest  []heavyCall `json:"heaviest"`
	Delivered []toolBytes `json:"delivered"`
	// DeliveredBytes is their total, the base of the shares: the totals' callBytes also holds the cancelled.
	DeliveredBytes int64 `json:"deliveredBytes"`
}

// toolBytes is a tool's share of the bytes delivered: the share is Bytes of the overview's DeliveredBytes.
type toolBytes struct {
	Server string `json:"server"`
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
}

// overview computes the overview of w for client ("" for all). Clients lists those of the period before the
// filter: the dashboard offers them all.
func (c *statsCache) overview(dir string, now time.Time, w statWindow, client string) *overview {
	days, truncated := c.days(dir, now, w.oldest(), w.last)
	o := &overview{statsHead: w.head(days, truncated, ""), Servers: []serverCalls{}, Tools: []*toolStats{}, Heaviest: []heavyCall{}, Delivered: []toolBytes{}}
	var prev statTotals
	var first int64
	clients := map[string]bool{}
	tools := map[toolKey]*toolStats{}
	for _, d := range days {
		if d.first != 0 && (first == 0 || d.first < first) {
			first = d.first
		}
		for i := range d.lines {
			l := &d.lines[i]
			k := &d.keys[l.key]
			if w.in(l.at) {
				clients[k.client] = true
			}
			switch {
			case client != "" && k.client != client:
			case l.at >= w.prev && l.at < w.from:
				prev.add(l, k.method)
			case w.in(l.at):
				o.add(&w, l, k.method)
				tk := toolKey{k.server, k.method, k.name}
				t := tools[tk]
				if t == nil {
					t = &toolStats{Server: k.server, Method: k.method, Name: k.name}
					tools[tk] = t
				}
				t.add(l, k.method)
				if l.bytes > 0 && k.method == "tools/call" && l.status != statusCancelled && l.status != statusReplayed {
					t.delivered += int64(l.bytes)
					o.DeliveredBytes += int64(l.bytes)
					o.Heaviest = keepHeaviest(o.Heaviest, heavyCall{Server: k.server, Tool: k.name, Time: time.Unix(0, l.at), Client: k.client, Bytes: l.bytes, Ms: msOf(l.ms), Status: statuses[l.status]})
				}
			}
		}
	}
	if first != 0 {
		o.First = time.Unix(0, first)
	}
	// Only when the day files reach back to the previous period's start: a partly deleted one would show a false rise.
	// The oldest file, not the oldest call: a quiet first day is still history.
	if prev.Calls > 0 && len(days) > 0 && days[0].day <= time.Unix(0, w.prev).Format(time.DateOnly) {
		o.Prev = &prev
	}
	// The same rule for the period itself: a comparison with a partly deleted period would show a false change.
	o.Covered = len(days) > 0 && days[0].day <= time.Unix(0, w.from).Format(time.DateOnly)
	o.Clients = slices.AppendSeq([]string{}, maps.Keys(clients))
	slices.Sort(o.Clients)
	calls := map[string]int{}
	for _, t := range tools {
		t.done()
		o.Tools = append(o.Tools, t)
		calls[t.Server] += t.Calls
		if t.delivered > 0 {
			o.Delivered = append(o.Delivered, toolBytes{t.Server, t.Name, t.delivered})
		}
	}
	slices.SortFunc(o.Delivered, func(a, b toolBytes) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Server, b.Server), cmp.Compare(a.Name, b.Name))
	})
	o.Delivered = o.Delivered[:min(len(o.Delivered), maxHeaviest)]
	slices.SortFunc(o.Tools, func(a, b *toolStats) int {
		return cmp.Or(cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Server, b.Server), cmp.Compare(a.Method, b.Method), cmp.Compare(a.Name, b.Name))
	})
	for s, n := range calls {
		o.Servers = append(o.Servers, serverCalls{s, n})
	}
	slices.SortFunc(o.Servers, func(a, b serverCalls) int {
		return cmp.Or(cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Server, b.Server))
	})
	return o
}

type errorCount struct {
	Text  string `json:"text"`
	Count int    `json:"count"`
}

// topTexts returns the maxErrors most frequent texts, by count then text; [] when there is none.
func topTexts(counts map[string]int) []errorCount {
	out := []errorCount{}
	for text, n := range counts {
		out = append(out, errorCount{text, n})
	}
	slices.SortFunc(out, func(a, b errorCount) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Text, b.Text)) })
	return out[:min(len(out), maxErrors)]
}

// duplicates counts the calls with the same arguments (argsHash): repeated is how many could have been spared,
// groups the argument sets sent more than once, top the most times one was sent.
type duplicates struct {
	Repeated int `json:"repeated"`
	Groups   int `json:"groups"`
	Top      int `json:"top"`
}

type clientCalls struct {
	Client string `json:"client"`
	Calls  int    `json:"calls"`
}

// heavyCall is one response. Server and Tool are set in the overview's ranking, where the tools are mixed.
type heavyCall struct {
	Server string    `json:"server,omitempty"`
	Tool   string    `json:"tool,omitempty"`
	Time   time.Time `json:"time"`
	Client string    `json:"client"`
	Bytes  int32     `json:"bytes"`
	Ms     float64   `json:"ms"`
	Status string    `json:"status"`
}

// heavier orders by size, the most recent first at equal size, then by name so that the order is always the same.
func heavier(a, b heavyCall) int {
	return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), b.Time.Compare(a.Time), cmp.Compare(a.Server, b.Server), cmp.Compare(a.Tool, b.Tool), cmp.Compare(a.Client, b.Client))
}

// keepHeaviest adds h to the maxHeaviest heaviest calls of list.
func keepHeaviest(list []heavyCall, h heavyCall) []heavyCall {
	if len(list) == maxHeaviest && h.Bytes < list[maxHeaviest-1].Bytes {
		return list
	}
	list = append(list, h)
	slices.SortFunc(list, heavier)
	return list[:min(len(list), maxHeaviest)]
}

// toolDetail is the Analysis tab's detail of one tool: why it fails, who calls it, how often with the same arguments.
type toolDetail struct {
	statsHead
	Errors     []errorCount  `json:"errors"`
	Intents    []errorCount  `json:"intents"` // text: the intent, the 20 most frequent; calls without one left out
	Duplicates duplicates    `json:"duplicates"`
	Clients    []clientCalls `json:"clients"`
	Heaviest   []heavyCall   `json:"heaviest"`
	P50Ms      float64       `json:"p50Ms"`
	P90Ms      float64       `json:"p90Ms"`
}

// tool computes the detail of k (name "" for a method without one) over period for client ("" for all).
// Heaviest leaves out the calls without a response (cancelled): they weigh nothing.
func (c *statsCache) tool(dir string, now time.Time, period, client string, k toolKey) (*toolDetail, error) {
	if k.server == "" || k.method == "" {
		return nil, errors.New("server and method are required")
	}
	w, err := newWindow(period, now)
	if err != nil {
		return nil, err
	}
	days, truncated := c.days(dir, now, w.oldest(), w.last)
	t := &toolDetail{statsHead: w.head(days, truncated, k.server), Clients: []clientCalls{}, Heaviest: []heavyCall{}}
	var ms []float32
	texts, intents := map[string]int{}, map[string]int{}
	hashes := map[uint64]int{}
	clients := map[string]int{}
	for _, d := range days {
		for i := range d.lines {
			l := &d.lines[i]
			lk := &d.keys[l.key]
			if !w.in(l.at) || lk.server != k.server || lk.method != k.method || lk.name != k.name || client != "" && lk.client != client {
				continue
			}
			t.add(&w, l, k.method)
			if l.status == statusReplayed {
				continue
			}
			clients[lk.client]++
			tx := d.texts[l.text]
			if l.failed() {
				texts[tx.err]++
			}
			if tx.intent != "" {
				intents[tx.intent]++
			}
			if l.hash != 0 {
				hashes[l.hash]++
			}
			if l.status != statusCancelled {
				ms = append(ms, l.ms)
			}
			if l.bytes > 0 {
				t.Heaviest = keepHeaviest(t.Heaviest, heavyCall{Time: time.Unix(0, l.at), Client: lk.client, Bytes: l.bytes, Ms: msOf(l.ms), Status: statuses[l.status]})
			}
		}
	}
	slices.Sort(ms)
	t.P50Ms, t.P90Ms = rank(ms, 50), rank(ms, 90)
	t.Errors, t.Intents = topTexts(texts), topTexts(intents)
	for _, n := range hashes {
		t.Duplicates.Repeated += n - 1
		if n > 1 {
			t.Duplicates.Groups++
		}
		t.Duplicates.Top = max(t.Duplicates.Top, n)
	}
	for name, n := range clients {
		t.Clients = append(t.Clients, clientCalls{name, n})
	}
	slices.SortFunc(t.Clients, func(a, b clientCalls) int {
		return cmp.Or(cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Client, b.Client))
	})
	return t, nil
}

// cleanupServer is a row of the Cleanup screen: what a server's tool list costs, how much of it the period called,
// how often a list was asked and a sleeping child woken.
type cleanupServer struct {
	Server     string    `json:"server"`
	Listed     time.Time `json:"listed,omitzero"`
	Tools      int       `json:"tools"`
	Partial    bool      `json:"partial"`
	ListBytes  int       `json:"listBytes"`
	Used       int       `json:"used"`
	Unused     []string  `json:"unused"`
	ListCalls  int       `json:"listCalls"`
	ListCached int       `json:"listCached"`
	Wakes      int       `json:"wakes"`
	WakeAvgMs  float64   `json:"wakeAvgMs"`
	WakeMaxMs  float64   `json:"wakeMaxMs"`

	list    eventRecord
	called  map[string]bool
	wakeSum float64
	wakeMax float32
}

// done turns the list and the counts into the row's figures. A tool called but not in the list counts nowhere: the
// list may be a first page, or older than the tool.
func (s *cleanupServer) done() {
	s.Listed, s.Tools, s.Partial, s.ListBytes = s.list.Time, len(s.list.Tools), s.list.Partial, s.list.Bytes
	for _, name := range s.list.Tools {
		if s.called[name] {
			s.Used++
		} else {
			s.Unused = append(s.Unused, name)
		}
	}
	slices.Sort(s.Unused)
	if s.Wakes > 0 {
		s.WakeAvgMs = msOf(float32(s.wakeSum / float64(s.Wakes)))
		s.WakeMaxMs = msOf(s.wakeMax)
	}
}

// cleanupReport is the Analysis tab's Cleanup screen.
type cleanupReport struct {
	Period    string           `json:"period"`
	From      time.Time        `json:"from"`
	To        time.Time        `json:"to"`
	Truncated bool             `json:"truncated"`
	Covered   bool             `json:"covered"`
	Servers   []*cleanupServer `json:"servers"`
}

// cleanup computes the Cleanup screen of period for client ("" for all), a row per name of servers (those configured
// and enabled now, sorted): a removed or disabled server has nothing left to clean. A server's list is its newest in
// the history, before the period too and of any client: a client asks it again only when it changed. A replayed call
// is left out, as in the overview: the client's call has its own line.
// shortcut: a list only in a day left out by maxStatLines is not seen nor flagged; flag it if a real history hits it.
func (c *statsCache) cleanup(dir string, now time.Time, period, client string, servers []string) (*cleanupReport, error) {
	w, err := newWindow(period, now)
	if err != nil {
		return nil, err
	}
	from := time.Unix(0, w.from)
	days, truncated := c.days(dir, now, from.Format(time.DateOnly), w.last)
	r := &cleanupReport{Period: w.period, From: from, To: time.Unix(0, w.to), Truncated: truncated, Servers: []*cleanupServer{}}
	// The overview's rule: a period whose first day files were deleted would show used tools as unused.
	r.Covered = len(days) > 0 && days[0].day <= from.Format(time.DateOnly)
	rows := map[string]*cleanupServer{}
	for _, name := range servers {
		s := &cleanupServer{Server: name, Unused: []string{}, called: map[string]bool{}}
		rows[name] = s
		r.Servers = append(r.Servers, s)
	}
	for _, d := range days {
		for _, e := range d.lists {
			if s := rows[e.Server]; s != nil && !e.Time.Before(s.list.Time) {
				s.list = e
			}
		}
		for i := range d.lines {
			l := &d.lines[i]
			if !w.in(l.at) || l.status == statusReplayed {
				continue
			}
			k := &d.keys[l.key]
			s := rows[k.server]
			if s == nil || client != "" && k.client != client {
				continue
			}
			switch k.method {
			case "tools/call":
				s.called[k.name] = true
			case "tools/list":
				s.ListCalls++
				if l.cached {
					s.ListCached++
				}
			}
			if l.wake > 0 {
				s.Wakes++
				s.wakeSum += float64(l.wake)
				s.wakeMax = max(s.wakeMax, l.wake)
			}
		}
	}
	for _, s := range r.Servers {
		s.done()
	}
	return r, nil
}

// analysisHandler serves the Analysis tab's overview, of a period or of a range of days: computed when the tab asks,
// never during a call.
func analysisHandler(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		now := time.Now()
		win, err := queryWindow(q, now)
		if err != nil {
			answer(w, nil, err)
			return
		}
		writeJSON(w, stats.overview(dir, now, win, q.Get("client")))
	}
}

// queryWindow reads the window of a query: period, or from and to.
func queryWindow(q url.Values, now time.Time) (statWindow, error) {
	win, err := newWindow(q.Get("period"), now)
	switch {
	case q.Has("period") && (q.Has("from") || q.Has("to")):
		err = errors.New("give period, or from and to, not both")
	case q.Has("from") || q.Has("to"):
		win, err = rangeWindow(q.Get("from"), q.Get("to"), now)
	}
	return win, err
}

// toolAnalysisHandler serves the Analysis tab's detail of a tool.
func toolAnalysisHandler(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		t, err := stats.tool(dir, time.Now(), q.Get("period"), q.Get("client"), toolKey{q.Get("server"), q.Get("method"), q.Get("name")})
		answer(w, t, err)
	}
}

// cleanupHandler serves the Analysis tab's Cleanup screen, for the servers configured and enabled now.
func cleanupHandler(reg *registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var names []string
		for _, s := range reg.list() {
			names = append(names, s.name)
		}
		q := r.URL.Query()
		c, err := stats.cleanup(reg.logDir, time.Now(), q.Get("period"), q.Get("client"), names)
		answer(w, c, err)
	}
}

// answer writes v, or err as a bad request: the files are read as they are, only the query can be wrong.
func answer(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, v)
}
