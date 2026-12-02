package main

import (
	"bufio"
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
	lines   chan []byte   // to writeFile, nil until persist: a slow disk (an antivirus scan) never holds up a request
	done    chan struct{} // closed when writeFile has ended (tests close lines to flush the file)
	dropped bool          // lines was full: said once in relay.log, not at every call
}

var activity activityLog

func (a *activityLog) add(c callRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	c.Seq = a.seq
	a.ring[a.seq%ringSize] = c
	if a.lines == nil {
		return
	}
	// Newline first: a line cut short by a crash or a full disk ends there, and this call starts a clean one.
	select {
	case a.lines <- append([]byte{'\n'}, mustJSON(c)...):
	default:
		if !a.dropped {
			a.dropped = true
			log.Printf("calls history: the disk is too slow, some calls are missing from calls.jsonl (the dashboard still shows them)")
		}
	}
}

func (a *activityLog) writeFile(w *rotatingFile) {
	defer close(a.done)
	defer w.Close()
	failed := false
	for line := range a.lines {
		_, err := w.Write(line)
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
	a.lines, a.done = make(chan []byte, 1024), make(chan struct{})
	go a.writeFile(newRotatingFile(path))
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

// record adds a finished client request to the activity log and to the server's per-client counters.
func (s *server) record(sess *session, r *http.Request, m msg, method string, start time.Time, status string, code int) {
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
	if status != "replayed" { // the replay's own record counts the client's call once
		cc.Calls++
	}
	if status == "error" || status == "tool error" {
		cc.Errors++
	}
	s.clients[key] = cc
	s.mu.Unlock()
	activity.add(callRecord{Time: start, Client: client, Version: ver, Server: s.name, Method: clip(method, 64), Name: clip(name, 200),
		Ms: float64(time.Since(start).Microseconds()) / 1000, Status: status, Code: code})
}

// outcome is the activity status of a final delivery.
func outcome(d delivery) (string, int) {
	switch {
	case d.code != 0:
		return "error", d.code
	case d.toolErr:
		return "tool error", 0
	}
	return "ok", 0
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
