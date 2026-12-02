package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// callRecord is one client request as the dashboard shows it. Never arguments or results: they may hold secrets.
// The one exception is ErrorText, the first 200 characters of an error message.
type callRecord struct {
	Seq     int64     `json:"seq"`
	Time    time.Time `json:"time"`
	Client  string    `json:"client"`
	Version string    `json:"clientVersion,omitempty"`
	Server  string    `json:"server"`
	Method  string    `json:"method"`
	Name    string    `json:"name,omitempty"` // tool, prompt or skill name, or resource URI
	Ms      float64   `json:"ms"`             // duration, µs precision: cached lists and relay answers take well under 1 ms
	Status  string    `json:"status"`         // ok, error (JSON-RPC error), tool error (isError result), cancelled (by the client, or it left first), replayed (a read-only call sent again after a crash)
	Code    int       `json:"code,omitempty"` // JSON-RPC error code
	// What tells a heavy, failing or slow-to-start call apart, still without its arguments or result.
	Bytes     int     `json:"bytes,omitempty"`     // final response sent to the client; 0 when cancelled or replayed
	ErrorText string  `json:"errorText,omitempty"` // start of the error message (200 characters), status error or tool error only
	Session   string  `json:"session,omitempty"`   // sessionHash of the session id; empty in 2026-07-28 (no session)
	Cached    bool    `json:"cached,omitempty"`    // answered from listCache while the server was asleep
	WakeMs    float64 `json:"wakeMs,omitempty"`    // wait for the child this call woke, µs precision like ms
	ArgsHash  string  `json:"argsHash,omitempty"`  // calls.jsonl only (writeFile): same tool and arguments, same hash
}

// callEnd is how a client request ended, for record.
type callEnd struct {
	status      string
	code, bytes int
	text        string
	cached      bool
	wake        time.Duration
}

// histLine is a call on its way to calls.jsonl.
// The queue holds params only up to maxHashedParams: a slow disk pins at most 1024 of them.
type histLine struct {
	c      callRecord
	params json.RawMessage // tools/call request params, for argsHash: never kept in the ring
}

type clientCount struct {
	Calls  int64 `json:"calls"`
	Errors int64 `json:"errors"`
}

const ringSize = 500

// activityLog keeps the last ringSize calls of all servers in a fixed array: RAM stays flat.
// Once persist is called, each call is also appended to a file, so the history survives a relay restart.
type activityLog struct {
	mu      sync.Mutex
	seq     int64
	ring    [ringSize]callRecord
	lines   chan histLine // to writeFile, nil until persist: a slow disk (an antivirus scan) never holds up a request
	done    chan struct{} // closed when writeFile has ended (tests close lines to flush the file)
	dropped bool          // lines was full: said once in relay.log, not at every call
}

var activity activityLog

func (a *activityLog) add(c callRecord, params json.RawMessage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	c.Seq = a.seq
	a.ring[a.seq%ringSize] = c
	if a.lines == nil {
		return
	}
	select {
	case a.lines <- histLine{c, params}: // marshalled by writeFile, off the request path
	default:
		if !a.dropped {
			a.dropped = true
			log.Printf("calls history: the disk is too slow, some calls are missing from calls.jsonl (the dashboard still shows them)")
		}
	}
}

// writeFile gets lines and done as arguments: a test may reset a.lines (under a.mu) while it drains.
func writeFile(lines <-chan histLine, done chan struct{}, w *rotatingFile, salt []byte) {
	defer close(done)
	defer w.Close()
	failed := false
	for l := range lines {
		if l.params != nil {
			l.c.ArgsHash = argsHash(salt, l.params)
		}
		// Newline first: a line cut short by a crash or a full disk ends there, and this call starts a clean one.
		_, err := w.Write(append([]byte{'\n'}, mustJSON(l.c)...))
		if err != nil && !failed {
			log.Printf("calls history: %v (the dashboard still shows the calls)", err)
		}
		failed = err != nil // said once per failure, again after a recovery
	}
}

// persist reloads the calls recorded in path by earlier runs, then appends each new call to it
// (5 MB, then path.1 like the logs). The numbering goes on from the last recorded call.
func (a *activityLog) persist(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.load(path + ".1") // older calls first
	a.load(path)
	a.lines, a.done = make(chan histLine, 1024), make(chan struct{})
	go writeFile(a.lines, a.done, newRotatingFile(path), historySalt(strings.TrimSuffix(path, ".jsonl")+".salt"))
}

// historySalt reads the argsHash key next to the history, or creates it: hashes stay comparable across restarts.
func historySalt(path string) []byte {
	salt, err := os.ReadFile(path)
	if err == nil && len(salt) == 32 {
		return salt
	}
	salt = make([]byte, 32)
	rand.Read(salt)
	if err == nil || os.IsNotExist(err) { // missing, or cut short by a crash
		err = os.WriteFile(path, salt, 0o600)
	}
	if err != nil {
		log.Printf("calls history: %v (argsHash only matches within this run)", err)
	}
	return salt
}

// argsHash tells calls with the same tool and arguments apart without writing the arguments. Keyed with the
// install's salt: a short or guessable value cannot be found back by hashing candidates.
// Only arguments are hashed, not _meta: forward rewrites the progress token.
func argsHash(salt []byte, params json.RawMessage) string {
	var p struct {
		Name      string
		Arguments json.RawMessage
	}
	json.Unmarshal(params, &p)
	var args any // missing arguments hash as null
	d := json.NewDecoder(bytes.NewReader(p.Arguments))
	d.UseNumber() // numbers as sent: a float64 round trip would merge large integers
	d.Decode(&args)
	h := hmac.New(sha256.New, salt)
	h.Write([]byte(p.Name + "\x00"))
	h.Write(mustJSON(args)) // sorted keys, no spaces: key order and layout do not change the hash
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// sessionHash names a session in the activity log: its id is a credential, a hash of it is not.
func sessionHash(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:6])
}

// errorText keeps the start of an error message, cut on a character: a whole one may be a long dump.
func errorText(s string) string {
	n := 0
	for i := range s {
		if n == 200 {
			s = s[:i]
			break
		}
		n++
	}
	return strings.Clone(s) // a slice would keep the whole message alive in the ring
}

func (a *activityLog) load(path string) {
	f, err := os.Open(path)
	if err != nil {
		return // no history yet
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c callRecord
		// Skipped: empty lines, a line cut short, anything out of order, and a number that would overflow seq.
		if json.Unmarshal(sc.Bytes(), &c) != nil || c.Seq <= a.seq || c.Seq > 1<<53 {
			continue
		}
		c.ArgsHash = "" // file only: the dashboard never gets it
		a.seq = c.Seq
		a.ring[c.Seq%ringSize] = c
	}
}

// since returns the calls after seq (at most the ringSize last ones) and the last seq.
func (a *activityLog) since(seq int64) ([]callRecord, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if seq > a.seq { // the relay restarted since the dashboard's last poll
		seq = 0
	}
	out := []callRecord{}
	for i := max(seq+1, a.seq-ringSize+1, 1); i <= a.seq; i++ {
		if c := a.ring[i%ringSize]; c.Seq == i { // a call the history file lost leaves a stale slot
			out = append(out, c)
		}
	}
	return out, a.seq
}

// maxClients bounds each server's per-client counters: client names come from the clients themselves.
// shortcut: names past the first 32 per server are counted as "other"; raise it if a real setup has more.
const maxClients = 32

// maxHashedParams bounds the tool call params queued for argsHash: 64 MB at most while the disk is slow.
const maxHashedParams = 64 << 10

// record adds a finished client request to the activity log and to the server's per-client counters.
func (s *server) record(sess *session, r *http.Request, m msg, method string, start time.Time, e callEnd) {
	var p struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
	}
	name := ""
	switch method {
	case "tools/call", "prompts/get", "skills/get":
		json.Unmarshal(m["params"], &p)
		name = p.Name
	case "resources/read":
		json.Unmarshal(m["params"], &p)
		// No user info, query or fragment: they may carry credentials.
		if u, err := url.Parse(p.URI); err == nil {
			u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
			name = u.String()
		}
	}
	s.mu.Lock()
	client, ver := sess.client, sess.clientVer
	if client == "" {
		client, ver = userAgent(r.UserAgent())
	}
	if client == "" {
		client = "unknown"
	}
	key := client
	if _, ok := s.clients[key]; !ok && len(s.clients) >= maxClients {
		key = "other"
	}
	cc := s.clients[key]
	if e.status != "replayed" { // the replay's own record counts the client's call once
		cc.Calls++
	}
	failed := e.status == "error" || e.status == "tool error"
	if failed {
		cc.Errors++
	}
	s.clients[key] = cc
	s.mu.Unlock()
	if !failed { // an error with code 0 is recorded ok: its message is not kept either
		e.text = ""
	}
	var params json.RawMessage
	// The replay's final record has the hash. shortcut: larger params get no argsHash; raise the cap if real duplicates are missed.
	if method == "tools/call" && e.status != "replayed" && len(m["params"]) <= maxHashedParams {
		params = m["params"]
	}
	activity.add(callRecord{Time: start, Client: client, Version: ver, Server: s.name, Method: clip(method, 64), Name: clip(name, 200),
		Ms: float64(time.Since(start).Microseconds()) / 1000, Status: e.status, Code: e.code,
		Bytes: e.bytes, ErrorText: e.text, Session: sess.hash, Cached: e.cached, WakeMs: float64(e.wake.Microseconds()) / 1000}, params)
}

// outcome is how a request ended with a final delivery.
func outcome(d delivery) callEnd {
	e := callEnd{status: "ok", bytes: len(d.data), text: d.text}
	switch {
	case d.code != 0:
		e.status, e.code = "error", d.code
	case d.toolErr:
		e.status = "tool error"
	}
	return e
}

// clientInfo reads an MCP clientInfo object ({"name", "version"}).
func clientInfo(raw json.RawMessage) (string, string) {
	var ci struct{ Name, Version string }
	json.Unmarshal(raw, &ci)
	return clip(ci.Name, 64), clip(ci.Version, 32)
}

// userAgent turns "python-httpx/0.28.1 ..." into ("python-httpx", "0.28.1"): the client of a request without clientInfo.
func userAgent(ua string) (string, string) {
	f := strings.Fields(ua)
	if len(f) == 0 {
		return "", ""
	}
	name, ver, _ := strings.Cut(f[0], "/")
	return clip(name, 64), clip(ver, 32)
}

// clip copies at most n bytes: a slice of a large request would keep all of it alive in the ring.
func clip(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.Clone(s)
}

// maxCallKeys bounds each server's per-method counters: method and tool names come from the clients.
// shortcut: past 256 distinct names per server, calls count as "other"; raise it if a real server has more tools.
const maxCallKeys = 256

func (s *server) count(method string, m msg) {
	method = clip(method, 64)
	if method == "tools/call" {
		var p struct {
			Name string `json:"name"`
		}
		json.Unmarshal(m["params"], &p)
		method += ":" + clip(p.Name, 128)
	}
	if _, ok := s.calls[method]; !ok && len(s.calls) >= maxCallKeys {
		method = "other"
	}
	s.calls[method]++
}
