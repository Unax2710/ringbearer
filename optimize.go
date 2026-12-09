package main

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// The response rules work on successful tools/call answers, on the text items of content only: dropEmpty, then
// compact, then spill. Each is "off", "observe" (measured, the client gets the server's text; the default) or "on"
// (applied).

const defaultSpillBytes, minSpillBytes = 20000, 2000

// A spilled text: the client gets its first spillHead bytes and the path of a file holding it all, kept spillKeep.
const spillHead, spillKeep = 2000, 7 * 24 * time.Hour

// optimizeDef is a server's "optimize" object; an absent rule is "observe".
type optimizeDef struct {
	Compact   string `json:"compact,omitempty"`
	DropEmpty string `json:"dropEmpty,omitempty"`
	Spill     string `json:"spill,omitempty"`
	unknown   string // a key that is no rule, refused by checkDef: a typo must not silently mean observe
}

// UnmarshalJSON notes an unknown key. A decoder's DisallowUnknownFields does not reach a type with its own
// UnmarshalJSON, and relay.json is read without it: checkDef refuses the key, for one server only, in both.
func (o *optimizeDef) UnmarshalJSON(b []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	for k := range keys {
		if !slices.ContainsFunc(optRules, func(r string) bool { return strings.EqualFold(r, k) }) { // encoding/json ignores case
			o.unknown = k
		}
	}
	type plain optimizeDef
	return json.Unmarshal(b, (*plain)(o))
}

// optRules are the rules as the gains list them.
var optRules = []string{"compact", "dropEmpty", "spill"}

// optCount is what a rule did to one response: the bytes of the text items it read, as the model reads them (not
// JSON-escaped), before and after. Kept only when it changed something; Applied when the client got the change.
type optCount struct {
	Rule    string `json:"rule"`
	Applied bool   `json:"applied,omitempty"`
	Before  int    `json:"before"`
	After   int    `json:"after"`
}

// optimize runs the rules on data, a successful tools/call response of tool as the relay delivers it. dropEmpty and
// compact read each text item that is a JSON object or array, any other text is never touched; spill reads every text
// item, for a client on this machine (local) only. A rule in observe is measured on the text the client gets; one in
// on changes it, and the next rule reads its output. Only an applied change rebuilds the response: with no rule on,
// the client gets data byte for byte. isError, images and structuredContent are left as they are.
func (s *server) optimize(data []byte, tool string, local bool) ([]byte, []optCount) {
	s.mu.Lock()
	o, ro, limit, logPath := s.def.Optimize, s.readOnly[tool], cmp.Or(s.def.SpillBytes, defaultSpillBytes), s.logPath
	s.mu.Unlock()
	type rule struct {
		name, mode string
		run        func([]byte) []byte
	}
	rules := slices.DeleteFunc([]rule{{"dropEmpty", o.DropEmpty, dropEmpty}, {"compact", o.Compact, compactJSON}}, func(r rule) bool {
		// dropEmpty changes data: only what a read-only tool returns, which nothing writes back.
		return r.mode == "off" || r.name == "dropEmpty" && !ro
	})
	// spill leaves the text in a file the client must read: a client on this machine, a read-only tool. No logPath in
	// tests: no folder. A text is never longer than its JSON string: a smaller response holds none over the limit.
	spill := o.Spill != "off" && ro && local && logPath != "" && len(data) > limit
	if len(rules) == 0 && !spill {
		return data, nil
	}
	if !spill && !mayHoldJSONText(data) { // most responses: nothing decoded
		return data, nil
	}
	// Typed: only the texts are copied, not the other fields (images, structuredContent).
	var resp struct {
		Result struct {
			Content           []struct{ Type, Text string }
			StructuredContent present
		}
	}
	if json.Unmarshal(data, &resp) != nil {
		return data, nil
	}
	// A client reading structuredContent would not see the cut.
	spill = spill && !bool(resp.Result.StructuredContent)
	before, after := make([]int, len(rules)), make([]int, len(rules))
	spilled := optCount{Rule: "spill", Applied: o.Spill == "on"}
	applied := map[int][]byte{} // content index -> text the client gets
	for n, c := range resp.Result.Content {
		if c.Type != "text" {
			continue
		}
		cur := []byte(c.Text)
		if t := strings.TrimLeft(c.Text, " \t\r\n"); t != "" && (t[0] == '{' || t[0] == '[') && json.Valid(cur) {
			for i, r := range rules {
				out := r.run(cur)
				before[i] += len(cur)
				after[i] += len(out)
				if r.mode == "on" {
					cur = out
				}
			}
		}
		if spill && len(cur) > limit {
			if out := s.spill(cur, filepath.Join(filepath.Dir(logPath), "spill"), spilled.Applied); out != nil {
				spilled.Before += len(cur)
				spilled.After += len(out)
				if spilled.Applied {
					cur = out
				}
			}
		}
		if len(cur) != len(c.Text) { // every rule only removes bytes
			applied[n] = cur
		}
	}
	var counts []optCount
	for i, r := range rules {
		if after[i] != before[i] {
			counts = append(counts, optCount{Rule: r.name, Applied: r.mode == "on", Before: before[i], After: after[i]})
		}
	}
	if spilled.Before > 0 {
		counts = append(counts, spilled)
	}
	if len(applied) > 0 {
		data = withTexts(data, applied)
	}
	return data, counts
}

// mayHoldJSONText is a cheap look at data, compact JSON, before any decoding: whether some "text" string starts,
// after spaces, with { or [. A false yes only costs the decoding.
func mayHoldJSONText(data []byte) bool {
	for rest := data; ; {
		i := bytes.Index(rest, []byte(`"text":"`))
		if i < 0 {
			return false
		}
		rest = rest[i+len(`"text":"`):]
		t := rest
		for len(t) > 1 && (t[0] == ' ' || t[0] == '\\' && strings.IndexByte("ntr", t[1]) >= 0) {
			if t[0] == '\\' {
				t = t[1:]
			}
			t = t[1:]
		}
		if len(t) > 0 && (t[0] == '{' || t[0] == '[') {
			return true
		}
	}
}

// withTexts returns data with the text of content items replaced. Encoded without HTML escaping: json.Marshal would
// turn each <, > and & of every field into six bytes. The keys of the message, of result and of each item come out
// sorted (as modernResult does), the values as they were.
func withTexts(data []byte, texts map[int][]byte) []byte {
	var m, res msg
	var content []msg
	json.Unmarshal(data, &m)
	json.Unmarshal(m["result"], &res)
	json.Unmarshal(res["content"], &content)
	for i, t := range texts {
		content[i]["text"] = rawJSON(string(t))
	}
	res["content"] = rawJSON(content)
	m["result"] = rawJSON(res)
	return rawJSON(m)
}

// rawJSON is mustJSON without HTML escaping, also inside json.RawMessage values.
func rawJSON(v any) []byte {
	b, err := marshal(v, "")
	if err != nil {
		panic(err) // as mustJSON: only values decoded from valid JSON
	}
	return bytes.TrimSuffix(b, []byte("\n"))
}

// present notes that a member is there and not null, without copying its value.
type present bool

func (p *present) UnmarshalJSON(b []byte) error {
	*p = string(b) != "null"
	return nil
}

// spill returns what the client gets for text, valid UTF-8 over the limit: its first spillHead bytes, cut on a whole
// character, then a line with its size and the absolute path of a file in dir holding it whole. write creates that
// file (0600, a random name: nothing from the server or tool); without it, the path is one of the same length, for the
// measure. nil: nothing to gain (the line would make it longer), or the file could not be written, which is logged
// and leaves the text whole.
func (s *server) spill(text []byte, dir string, write bool) []byte {
	n := spillHead
	for !utf8.RuneStart(text[n]) {
		n--
	}
	path := filepath.Join(dir, rand.Text()+".txt")
	// On a copy of the start: text is written whole below.
	out := fmt.Appendf(slices.Clone(text[:n]), "\n\n[ringbearer: response cut after %d of its %d bytes. The whole response is in the file %s: read it there for the rest.]", n, len(text), path)
	if len(out) >= len(text) {
		return nil
	}
	if write {
		if err := writeSpill(dir, path, text); err != nil {
			s.event("spill: %v; the response is delivered whole", err)
			return nil
		}
	}
	return out
}

// writeSpill creates path in dir with text, after purging dir if that was not done in the last hour.
func writeSpill(dir, path string, text []byte) error {
	if now := time.Now().UnixNano(); now-spillPurged.Load() > int64(time.Hour) {
		spillPurged.Store(now)
		purgeSpill(dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(text)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(path)
	}
	return err
}

// spillPurged is when a spill last purged its folder (UnixNano): a folder of many files is not listed on each write.
var spillPurged atomic.Int64

// purgeSpill removes the spilled files older than spillKeep, at start and at most hourly on a new one: no goroutine.
// Only the names spill gives (rand.Text, 26 characters of base32, and .txt): any other file there stays.
func purgeSpill(dir string) {
	entries, _ := os.ReadDir(dir) // no folder yet: nothing to purge
	for _, e := range entries {
		n := e.Name()
		if len(n) != 30 || !strings.HasSuffix(n, ".txt") || strings.Trim(n[:26], "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
			continue
		}
		if i, err := e.Info(); err == nil && i.Mode().IsRegular() && time.Since(i.ModTime()) > spillKeep {
			os.Remove(filepath.Join(dir, n))
		}
	}
}

// localClient reports whether the client of r runs on this machine, where it can read a spilled file: connected over
// loopback (a stdio bridge dials the relay there), to a loopback name, with no proxy header. A reverse proxy or tunnel
// on this machine, whose clients may be anywhere, connects over loopback too, but most send a public Host or one of
// these headers. One that sends neither (ssh -L or -R, a proxy rewriting Host to loopback) is taken for local: the docs
// say to keep spill in observe or off there.
func localClient(r *http.Request) bool {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	h := hostname(r.Host)
	proxied := slices.ContainsFunc(proxyHeaders, func(k string) bool { return r.Header.Get(k) != "" })
	return !proxied && net.ParseIP(host).IsLoopback() && (h == "localhost" || net.ParseIP(h).IsLoopback())
}

// proxyHeaders are what reverse proxies, tunnels and CDNs add to a request they pass on.
var proxyHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-IP", "Via", "CF-Connecting-IP", "True-Client-IP"}

// compactJSON is json.Compact of b, valid JSON: no loss, key order and numbers as they are.
func compactJSON(b []byte) []byte {
	var buf bytes.Buffer
	json.Compact(&buf, b)
	return buf.Bytes()
}

// dropEmpty removes, at any depth, the object members whose value is null, "", [] or {}, an object emptied by this
// cleaning included. Array items stay: their position may mean something. All the rest stays byte for byte, key
// order, numbers and layout included. b is a valid JSON object or array.
func dropEmpty(b []byte) []byte {
	d := dropper{in: b, out: make([]byte, 0, len(b))}
	d.space()
	d.value()
	d.space()
	return d.out
}

// dropper copies in to out, value by value, from i.
type dropper struct {
	in, out []byte
	i       int
}

func (d *dropper) space() {
	for d.i < len(d.in) && strings.IndexByte(" \t\r\n", d.in[d.i]) >= 0 {
		d.out = append(d.out, d.in[d.i])
		d.i++
	}
}

// value copies the value at i, cleaned, and reports whether it is empty.
func (d *dropper) value() bool {
	start := d.i
	switch d.in[d.i] {
	case '{':
		return d.object()
	case '[':
		return d.array()
	case '"':
		for d.i++; d.in[d.i] != '"'; d.i++ {
			if d.in[d.i] == '\\' {
				d.i++
			}
		}
		d.i++
	default: // number, true, false or null
		for d.i < len(d.in) && strings.IndexByte(",]} \t\r\n", d.in[d.i]) < 0 {
			d.i++
		}
	}
	v := d.in[start:d.i]
	d.out = append(d.out, v...)
	return string(v) == "null" || string(v) == `""`
}

// object copies a member with the comma before it and the spaces around it, and takes it back when its value is
// empty; the spaces before the closing brace stay.
func (d *dropper) object() bool {
	d.out = append(d.out, '{')
	d.i++
	kept := false
	for first := true; ; first = false {
		mark := len(d.out)
		if !first {
			d.i++ // ','
			if kept {
				d.out = append(d.out, ',')
			}
		}
		d.space()
		if d.in[d.i] == '}' { // {}
			break
		}
		d.value() // the key
		d.space()
		d.out = append(d.out, ':')
		d.i++
		d.space()
		empty := d.value()
		w := len(d.out)
		d.space()
		if empty {
			if d.in[d.i] != '}' {
				w = len(d.out)
			}
			d.out = append(d.out[:mark], d.out[w:]...)
		} else {
			kept = true
		}
		if d.in[d.i] == '}' {
			break
		}
	}
	d.i++
	d.out = append(d.out, '}')
	return !kept
}

func (d *dropper) array() bool {
	d.out = append(d.out, '[')
	d.i++
	d.space()
	empty := d.in[d.i] == ']'
	for d.in[d.i] != ']' {
		d.value()
		d.space()
		if d.in[d.i] == ',' {
			d.out = append(d.out, ',')
			d.i++
			d.space()
		}
	}
	d.i++
	d.out = append(d.out, ']')
	return empty
}

// statOpt is a rule's count on one response, as a statDay keeps it; key is the call's statKey.
type statOpt struct {
	at, before, after int64
	key               int32
	rule              uint8
	applied           bool
}

type gainCount struct {
	Calls  int   `json:"calls"`
	Before int64 `json:"before"`
	After  int64 `json:"after"`
}

type ruleGains struct {
	Rule     string    `json:"rule"`
	Observed gainCount `json:"observed"`
	Applied  gainCount `json:"applied"`
}

func (g *ruleGains) add(o *statOpt) {
	c := &g.Observed
	if o.applied {
		c = &g.Applied
	}
	c.Calls++
	c.Before += o.before
	c.After += o.after
}

func (g *ruleGains) saved() int64 {
	return g.Observed.Before - g.Observed.After + g.Applied.Before - g.Applied.After
}

type toolGains struct {
	Server string `json:"server"`
	Name   string `json:"name"`
	ruleGains
}

// gainsReport is GET /admin/analysis/gains: every rule in optRules' order, and a row per server, tool and rule
// that changed something, the most bytes saved (observed and applied) first. Truncated as the overview's: older days
// left out by the line cap, in this period or the previous one.
type gainsReport struct {
	Rules     []*ruleGains `json:"rules"`
	Tools     []*toolGains `json:"tools"`
	Previous  *gainsReport `json:"previous,omitempty"`
	Truncated bool         `json:"truncated"`
}

// gainsOf sums the rules' counts of the responses from from to to, of client ("" for all).
func gainsOf(days []*statDay, from, to int64, client string) *gainsReport {
	g := &gainsReport{Tools: []*toolGains{}}
	for _, r := range optRules {
		g.Rules = append(g.Rules, &ruleGains{Rule: r})
	}
	type key struct {
		server, name string
		rule         uint8
	}
	tools := map[key]*toolGains{}
	for _, d := range days {
		for i := range d.opts {
			o := &d.opts[i]
			k := &d.keys[o.key]
			if o.at < from || o.at >= to || client != "" && k.client != client {
				continue
			}
			g.Rules[o.rule].add(o)
			tk := key{k.server, k.name, o.rule}
			t := tools[tk]
			if t == nil {
				t = &toolGains{Server: k.server, Name: k.name, ruleGains: ruleGains{Rule: optRules[o.rule]}}
				tools[tk] = t
				g.Tools = append(g.Tools, t)
			}
			t.add(o)
		}
	}
	slices.SortFunc(g.Tools, func(a, b *toolGains) int {
		return cmp.Or(cmp.Compare(b.saved(), a.saved()), cmp.Compare(a.Server, b.Server), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Rule, b.Rule))
	})
	return g
}

// gainsHandler serves the rules' gains, with those of the previous period, as long, when the day files reach back to
// its start and it has some (as the overview's prev).
func gainsHandler(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		now := time.Now()
		win, err := queryWindow(q, now)
		if err != nil {
			answer(w, nil, err)
			return
		}
		days, truncated := stats.days(dir, now, win.oldest(), win.last)
		g := gainsOf(days, win.from, win.to, q.Get("client"))
		g.Truncated = truncated
		p := gainsOf(days, win.prev, win.from, q.Get("client"))
		p.Truncated = truncated
		if len(p.Tools) > 0 && days[0].day <= time.Unix(0, win.prev).Format(time.DateOnly) {
			g.Previous = p
		}
		writeJSON(w, g)
	}
}
