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
var markers = []string{"relay start", "crash", "restart", "config"}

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
	texts  []string
	events []eventRecord
}

// statLine is a call, small: the cache holds up to maxStatLines of them. at is in Unix ns, hash 0 when none.
type statLine struct {
	at     int64
	ms     float32
	bytes  int32
	key    int32
	text   int32
	hash   uint64
	status uint8
}

type statKey struct {
	client, server, method, name string
}

// dayLine is what the analysis reads of a day file line: a call or an event, never a tool list's names.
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
	ArgsHash  string    `json:"argsHash"`
	Event     string    `json:"event"`
	Detail    string    `json:"detail"`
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
		lines += len(d.lines)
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
	d := &statDay{texts: []string{""}}
	keys := map[statKey]int32{}
	texts := map[string]int32{"": 0}
	for b := range bytes.Lines(data) {
		b = bytes.TrimSuffix(b, []byte("\n"))
		var l dayLine
		switch {
		case len(b) == 0:
		case json.Unmarshal(b, &l) != nil: // cut short by a crash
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

func (d *statDay) add(l *dayLine, keys map[statKey]int32, texts map[string]int32) {
	s := statLine{at: l.Time.UnixNano(), ms: float32(l.Ms), bytes: int32(min(l.Bytes, math.MaxInt32)), status: statusOf(l.Status)}
	s.key = intern(statKey{l.Client, l.Server, l.Method, l.Name}, &d.keys, keys)
	s.text = intern(l.ErrorText, &d.texts, texts)
	s.hash, _ = strconv.ParseUint(l.ArgsHash, 16, 64)
	if d.first == 0 || s.at < d.first {
		d.first = s.at
	}
	d.lines = append(d.lines, s)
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
// are not requests, the base of the error rate, as in the dashboard's Activity.
type statTotals struct {
	Calls    int   `json:"calls"`
	Requests int   `json:"requests"`
	Errors   int   `json:"errors"`
	Bytes    int64 `json:"bytes"`
	Replayed int   `json:"replayed"`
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
// tool's), sizes the calls without a response.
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

	t     statTotals
	ms    []float32
	sized int64
}

func (s *toolStats) add(l *statLine, method string) {
	s.t.add(l, method)
	if l.status == statusReplayed {
		return
	}
	if l.status != statusCancelled {
		s.ms = append(s.ms, l.ms)
	}
	if l.bytes > 0 {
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
		s.AvgBytes = int64(math.Round(float64(s.t.Bytes) / float64(s.sized)))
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
}

// overview computes the overview of w for client ("" for all). Clients lists those of the period before the
// filter: the dashboard offers them all.
func (c *statsCache) overview(dir string, now time.Time, w statWindow, client string) *overview {
	days, truncated := c.days(dir, now, w.oldest(), w.last)
	o := &overview{statsHead: w.head(days, truncated, ""), Servers: []serverCalls{}, Tools: []*toolStats{}}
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
	}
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

type heavyCall struct {
	Time   time.Time `json:"time"`
	Client string    `json:"client"`
	Bytes  int32     `json:"bytes"`
	Ms     float64   `json:"ms"`
	Status string    `json:"status"`
}

// heavier orders by size, the most recent first at equal size.
func heavier(a, b heavyCall) int {
	return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), b.Time.Compare(a.Time))
}

// toolDetail is the Analysis tab's detail of one tool: why it fails, who calls it, how often with the same arguments.
type toolDetail struct {
	statsHead
	Errors     []errorCount  `json:"errors"`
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
	t := &toolDetail{statsHead: w.head(days, truncated, k.server), Errors: []errorCount{}, Clients: []clientCalls{}, Heaviest: []heavyCall{}}
	var ms []float32
	texts := map[string]int{}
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
			if l.failed() {
				texts[d.texts[l.text]]++
			}
			if l.hash != 0 {
				hashes[l.hash]++
			}
			if l.status != statusCancelled {
				ms = append(ms, l.ms)
			}
			if l.bytes > 0 && (len(t.Heaviest) < maxHeaviest || l.bytes >= t.Heaviest[maxHeaviest-1].Bytes) {
				t.Heaviest = append(t.Heaviest, heavyCall{Time: time.Unix(0, l.at), Client: lk.client, Bytes: l.bytes, Ms: msOf(l.ms), Status: statuses[l.status]})
				slices.SortFunc(t.Heaviest, heavier)
				t.Heaviest = t.Heaviest[:min(len(t.Heaviest), maxHeaviest)]
			}
		}
	}
	slices.Sort(ms)
	t.P50Ms, t.P90Ms = rank(ms, 50), rank(ms, 90)
	for text, n := range texts {
		t.Errors = append(t.Errors, errorCount{text, n})
	}
	slices.SortFunc(t.Errors, func(a, b errorCount) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Text, b.Text)) })
	t.Errors = t.Errors[:min(len(t.Errors), maxErrors)]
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

// analysisHandler serves the Analysis tab's overview, of a period or of a range of days: computed when the tab asks,
// never during a call.
func analysisHandler(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		now := time.Now()
		win, err := newWindow(q.Get("period"), now)
		switch {
		case q.Has("period") && (q.Has("from") || q.Has("to")):
			err = errors.New("give period, or from and to, not both")
		case q.Has("from") || q.Has("to"):
			win, err = rangeWindow(q.Get("from"), q.Get("to"), now)
		}
		if err != nil {
			answer(w, nil, err)
			return
		}
		writeJSON(w, stats.overview(dir, now, win, q.Get("client")))
	}
}

// toolAnalysisHandler serves the Analysis tab's detail of a tool.
func toolAnalysisHandler(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		t, err := stats.tool(dir, time.Now(), q.Get("period"), q.Get("client"), toolKey{q.Get("server"), q.Get("method"), q.Get("name")})
		answer(w, t, err)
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
