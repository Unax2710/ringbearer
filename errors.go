package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GET /admin/analysis/errors is the Analysis tab's Errors view: the failed calls of a period (status "error" or
// "tool error", as the overview's totals.errors; a call the client cancelled is not a failure), grouped by server,
// method, tool name and normalized message. Parameters: period, or from and to, and client, as GET /admin/analysis;
// within, in seconds (1 to 3600, default 60), for the repeated attempts. A bad parameter answers 400 with a text.
//
// The answer's fields are stable, the dashboard reads them:
//
//	period, from, to    as the overview ("range" with from and to)
//	covered             false when the day files do not reach back to from: the figures are partial
//	within              the seconds used for the repeated attempts
//	failed              failed calls in the period
//	noMessage           of which no message was kept (written before 0.7.0, or a failure over 64 KB): a gap, not "no error"
//	repeated            of which repeated attempts (see repeats)
//	groupsTotal         number of groups, before the cut at 200
//	groups              by count, then the newest last first, at most 200:
//	  server, method, name
//	  message           normalized: quoted values as '…', a token with a digit (number, id, hash) as <n>; "" when none kept
//	  noMessage         true when no message was kept
//	  example           the newest message as kept (200 characters at most)
//	  kind              invalid, guard, timeout, cancelled, crash, other (a message no rule knows), unknown (no message)
//	  count, repeated   calls, and repeated attempts among them
//	  first, last       start times of the first and newest call
//	  clients           [{client, calls}], by calls then name
//	  argNames          [{names, count}], by count: the argument names (never the values) of each call, names [] when
//	                    it had none; calls written before the names were kept are left out
//	  intents           [{text, count}], by count then text, at most 20: why the model made these calls; calls without an
//	                    intent are left out
//	repeats            newest first, at most 100: a call of the same tool (server, method, name) failing again in the
//	                    same session less than within seconds after the previous failure ended, the session's client
//	                    when it has no session:
//	  time, server, method, name, client
//	  session           the session hash, "" when none
//	  afterMs           the wait since the previous failure ended
//	  kind, message     as in groups
//
// Every list is [] when empty, never null.

const (
	defaultWithin  = 60
	maxWithin      = 3600
	maxErrorGroups = 200
	maxRepeats     = 100
)

type errorReport struct {
	Period      string          `json:"period"`
	From        time.Time       `json:"from"`
	To          time.Time       `json:"to"`
	Covered     bool            `json:"covered"`
	Within      int             `json:"within"`
	Failed      int             `json:"failed"`
	NoMessage   int             `json:"noMessage"`
	Repeated    int             `json:"repeated"`
	GroupsTotal int             `json:"groupsTotal"`
	Groups      []*errorGroup   `json:"groups"`
	Repeats     []repeatAttempt `json:"repeats"`
}

type errorGroup struct {
	Server    string        `json:"server"`
	Method    string        `json:"method"`
	Name      string        `json:"name"`
	Message   string        `json:"message"`
	NoMessage bool          `json:"noMessage"`
	Example   string        `json:"example"`
	Kind      string        `json:"kind"`
	Count     int           `json:"count"`
	Repeated  int           `json:"repeated"`
	First     time.Time     `json:"first"`
	Last      time.Time     `json:"last"`
	Clients   []clientCalls `json:"clients"`
	ArgNames  []*argSet     `json:"argNames"`
	Intents   []errorCount  `json:"intents"`

	clients map[string]int
	args    map[string]*argSet
	intents map[string]int
}

type argSet struct {
	Names []string `json:"names"`
	Count int      `json:"count"`
}

type repeatAttempt struct {
	Time    time.Time `json:"time"`
	Server  string    `json:"server"`
	Method  string    `json:"method"`
	Name    string    `json:"name"`
	Client  string    `json:"client"`
	Session string    `json:"session"`
	AfterMs int64     `json:"afterMs"`
	Kind    string    `json:"kind"`
	Message string    `json:"message"`
}

// kindRules are tried in order on the message: the relay's own texts first (a stopped or late server), then the usual
// words of a server's refusal or of a bad argument. "refus" also matches a French "refusé".
var kindRules = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"crash", regexp.MustCompile(`(?i)stopped during the request|unavailable|process stopped|maintenance|crash|restart|exited|broken pipe|connection (?:reset|closed)`)},
	{"timeout", regexp.MustCompile(`(?i)time ?out|timed out|deadline|not ready after|no response within`)},
	{"cancelled", regexp.MustCompile(`(?i)cancel`)},
	{"guard", regexp.MustCompile(`(?i)refus|not allowed|forbidden|denied|not permitted|blocked|read-only|readonly|disabled`)},
	{"invalid", regexp.MustCompile(`(?i)invalid|unknown|missing|required|must be|expected|not found|does not exist|no such|malformed|cannot be|syntax`)},
}

// errorKind sorts a failure by its message, then by its JSON-RPC code (invalid params, method or tool not found).
func errorKind(code int, text string) string {
	if text == "" {
		return "unknown"
	}
	for _, r := range kindRules {
		if r.re.MatchString(text) {
			return r.kind
		}
	}
	if code == -32602 || code == -32601 {
		return "invalid"
	}
	return "other"
}

// quotedRe finds a quoted value. An opening quote follows a non-word character: the apostrophe of "can't" opens nothing.
var quotedRe = regexp.MustCompile(`(^|\W)('[^'\n]*'|"[^"\n]*"|` + "`[^`\\n]*`)")

// digitRe finds a token with a digit: a number, an id, a hash, a version. A final dot ends the sentence, not the token.
var digitRe = regexp.MustCompile(`[\w-]*\d(?:[\w-]|\.\w)*`)

// normalizeError replaces what changes from one call to the next, so the same mistake makes one group.
func normalizeError(text string) string {
	return digitRe.ReplaceAllString(quotedRe.ReplaceAllString(text, "${1}'…'"), "<n>")
}

// errorsOf computes the Errors view of w for client ("" for all), repeats within seconds apart.
// shortcut: every failed call of the period is held at once; cap it if a real history has millions.
func errorsOf(dir string, w statWindow, client string, within int) *errorReport {
	from := time.Unix(0, w.from)
	first := from.Format(time.DateOnly)
	r := &errorReport{Period: w.period, From: from, To: time.Unix(0, w.to), Within: within, Groups: []*errorGroup{}, Repeats: []repeatAttempt{}}
	files := dayFiles(dir)
	if len(files) > 0 { // the overview's rule: a period whose first day files were deleted shows fewer errors than it had
		oldest, _ := dayFile(files[0])
		r.Covered = oldest <= first
	}
	var calls []callRecord
	for _, name := range files {
		// A call is written when it ends: the period's are in its first day's file and after, up to w.last for a range.
		if day, _ := dayFile(name); day < first || w.last != "" && day > w.last {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name)) // whole, then closed: Windows cannot delete an open file
		if err != nil {
			continue
		}
		for b := range bytes.Lines(data) {
			if !bytes.Contains(b, []byte(`"status":"error"`)) && !bytes.Contains(b, []byte(`"status":"tool error"`)) {
				continue // most lines succeed: not decoded
			}
			var c callRecord
			if json.Unmarshal(b, &c) != nil || c.Seq <= 0 || c.Status != "error" && c.Status != "tool error" ||
				!w.in(c.Time.UnixNano()) || client != "" && c.Client != client {
				continue
			}
			calls = append(calls, c)
		}
	}
	// By start time: the files are in end order.
	slices.SortStableFunc(calls, func(a, b callRecord) int { return a.Time.Compare(b.Time) })
	type groupKey struct{ server, method, name, message, kind string }
	type attemptKey struct{ who, server, method, name string }
	groups := map[groupKey]*errorGroup{}
	ends := map[attemptKey]time.Time{}
	for _, c := range calls {
		message, kind := normalizeError(c.ErrorText), errorKind(c.Code, c.ErrorText)
		k := groupKey{c.Server, c.Method, c.Name, message, kind}
		g := groups[k]
		if g == nil {
			g = &errorGroup{Server: c.Server, Method: c.Method, Name: c.Name, Message: message, NoMessage: c.ErrorText == "", Kind: kind,
				First: c.Time, Clients: []clientCalls{}, ArgNames: []*argSet{}, clients: map[string]int{}, args: map[string]*argSet{},
				intents: map[string]int{}}
			groups[k] = g
			r.Groups = append(r.Groups, g)
		}
		g.Count++
		g.Last, g.Example = c.Time, c.ErrorText
		g.clients[c.Client]++
		if c.Intent != "" {
			g.intents[c.Intent]++
		}
		if c.ArgNames != nil {
			key := strings.Join(c.ArgNames, "\x00")
			if g.args[key] == nil {
				g.args[key] = &argSet{Names: c.ArgNames}
				g.ArgNames = append(g.ArgNames, g.args[key])
			}
			g.args[key].Count++
		}
		r.Failed++
		if c.ErrorText == "" {
			r.NoMessage++
		}
		// shortcut: without a session (before 0.7.0, a 2026-07-28 client) the client stands for it, and only failures are
		// read, so a success between two of them is not seen; read every line if real repeats prove to be false.
		who := c.Session
		if who == "" {
			who = "client " + c.Client
		}
		ak := attemptKey{who, c.Server, c.Method, c.Name}
		if prev, ok := ends[ak]; ok {
			// A call started before the previous one ended ran alongside it: not an attempt made after the failure.
			if gap := c.Time.Sub(prev); gap >= 0 && gap < time.Duration(within)*time.Second {
				g.Repeated++
				r.Repeated++
				r.Repeats = append(r.Repeats, repeatAttempt{Time: c.Time, Server: c.Server, Method: c.Method, Name: c.Name,
					Client: c.Client, Session: c.Session, AfterMs: gap.Milliseconds(), Kind: kind, Message: message})
			}
		}
		if end := c.Time.Add(time.Duration(c.Ms * float64(time.Millisecond))); end.After(ends[ak]) {
			ends[ak] = end
		}
	}
	for _, g := range r.Groups {
		for name, n := range g.clients {
			g.Clients = append(g.Clients, clientCalls{name, n})
		}
		slices.SortFunc(g.Clients, func(a, b clientCalls) int {
			return cmp.Or(cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Client, b.Client))
		})
		slices.SortStableFunc(g.ArgNames, func(a, b *argSet) int { return cmp.Compare(b.Count, a.Count) })
		g.Intents = topTexts(g.intents)
	}
	slices.SortFunc(r.Groups, func(a, b *errorGroup) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), b.Last.Compare(a.Last), cmp.Compare(a.Server, b.Server),
			cmp.Compare(a.Method, b.Method), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Message, b.Message), cmp.Compare(a.Kind, b.Kind))
	})
	r.GroupsTotal = len(r.Groups)
	r.Groups = r.Groups[:min(len(r.Groups), maxErrorGroups)]
	slices.Reverse(r.Repeats)
	r.Repeats = r.Repeats[:min(len(r.Repeats), maxRepeats)]
	return r
}

// errorsHandler serves the Analysis tab's Errors view: computed when the tab asks, never during a call.
func errorsHandler(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		now := time.Now()
		win, err := queryWindow(q, now)
		within := defaultWithin
		if err == nil && q.Has("within") {
			if within, err = strconv.Atoi(q.Get("within")); err != nil || within < 1 || within > maxWithin {
				err = fmt.Errorf("within must be a number of seconds from 1 to %d, not %q", maxWithin, q.Get("within"))
			}
		}
		if err != nil {
			answer(w, nil, err)
			return
		}
		writeJSON(w, errorsOf(dir, win, q.Get("client"), within))
	}
}
