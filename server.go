package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// msg keeps every JSON-RPC member raw: the relay only touches ids, progress tokens
// and initialize, so unknown methods, extensions and capabilities pass through unchanged.
type msg map[string]json.RawMessage

var v2 = json.RawMessage(`"2.0"`)

type delivery struct {
	data    []byte
	final   bool
	code    int    // final only: JSON-RPC error code, 0 for a result
	toolErr bool   // final only: a result with isError
	text    string // final only: start of the error message (errorText), for the activity log
	// final only: the client cancelled it, nothing to send back (MCP: no response to a cancelled request)
	cancelled bool
	stopped   bool // final only: the child died before answering, the request may have run
}

// pending is a request forwarded to the child and not yet answered.
type pending struct {
	sess    *session // nil for the relay's own initialize
	origID  json.RawMessage
	origTok json.RawMessage
	modern  string    // method of a 2026-07-28 request, whose result needs the fields that revision requires
	cacheAs string    // listCache key of an un-paginated list request, "" otherwise
	sent    time.Time // when it went to the child, for watchHung
	tool    bool      // a tools/call: its failures are answered as isError results
	// All sends happen under server.mu and progress always leaves a free slot:
	// the final response is never blocked.
	ch chan delivery
}

type session struct {
	stream chan []byte      // open GET stream, nil otherwise
	byOrig map[string]int64 // client request id -> relay id, for cancellation
	// 2026-07-28 subscriptions/listen stream only: its id and the notification methods it asked for.
	subID json.RawMessage
	want  map[string]bool
	// list_changed notifications that found the stream full, by method: sent as soon as it has room. Under server.mu.
	held map[string][]byte
	// From clientInfo (initialize, or 2026-07-28 _meta), for the activity log. Under server.mu.
	client, clientVer string
	sse               context.Context // legacy HTTP+SSE session: lives as long as its GET stream; nil otherwise
	running           int             // requests being served, under server.mu
	hash              string          // sessionHash of its id, for the activity log; set before the session is shared
	// Streamable HTTP session: last request or GET stream end, under server.mu; see expireSessions.
	lastSeen time.Time

	// Closed when a newer GET stream replaces the open one, which then ends. Under server.mu.
	streamEnd chan struct{}
}

// sessionTTL is how long an unused Streamable HTTP session is kept. Generous: a purged client only
// re-initializes once (404), but a short value would do that to every client idle over a coffee break.
var sessionTTL = 30 * time.Minute

// A client request waiting longer than hungAfter makes the relay ping the child; no answer within pingTimeout
// means a frozen child (alive, but not reading or not answering), which is killed and restarted. See watchHung.
var hungAfter, pingTimeout = time.Minute, 10 * time.Second

type server struct {
	name string
	def  serverDef
	log  io.Writer

	// Cap of the restart backoff, set before supervise starts. A field, not a constant: a test reaches the cap
	// without a minute of crashes, and without racing the supervisors other tests left behind (a package variable).
	maxBackoff time.Duration
	// Copies of hungAfter and pingTimeout taken by newServer: a test changes them without racing older supervisors.
	hungAfter, pingTimeout time.Duration

	heard atomic.Int64 // UnixNano of the last line the child wrote on stdout, for watchHung

	wmu sync.Mutex // serializes writes to the child's stdin

	mu         sync.Mutex
	stdin      io.Writer
	kill       func()
	ready      chan struct{} // closed when the current child has answered initialize
	initParams json.RawMessage
	paramsSet  chan struct{} // closed when the first client has supplied its initialize params
	initResult json.RawMessage
	initStale  bool // definition changed since initResult: new sessions wait for the next child's
	nextID     int64
	pending    map[int64]*pending
	sessions   map[string]*session
	listeners  map[*session]bool          // open 2026-07-28 subscriptions/listen streams
	listCache  map[string]json.RawMessage // method -> last un-paginated list result, served while asleep
	readOnly   map[string]bool            // tools marked readOnlyHint in the last un-paginated tools/list; kept across crashes
	ownIntent  map[string]bool            // tools whose own schema has an intent argument (intent.go): theirs, never removed
	stopped    bool                       // stopped via the admin API
	removed    bool                       // gone from the config: supervise exits and closes the log
	manual     bool                       // restart requested via the admin API, or idle stop: not a crash
	asleep     bool                       // idleTimeout set and no child until the next request
	lastUsed   time.Time                  // last client request (or ready, admin start), for the idle stop
	wake       chan struct{}              // nudges supervise; the flags it re-checks decide, so a stale token is harmless
	gone       chan struct{}              // closed by remove: ends the open streams, whose clients then reconnect and get 404

	state      string
	pid        int
	job        *job
	startedAt  time.Time
	restarts   int
	lastExit   string
	calls      map[string]int64
	clients    map[string]clientCount
	errors     int64
	lastCPU    time.Duration // last sample, to compute CPU % between two samples at least 1 s apart
	lastSample time.Time
	cpuPct     float64

	logPath string // for /admin/logs; empty in tests
}

func newServer(name string, def serverDef, logw io.Writer) *server {
	s := &server{
		name: name, def: def, log: logw, maxBackoff: time.Minute, hungAfter: hungAfter, pingTimeout: pingTimeout,
		ready: make(chan struct{}), paramsSet: make(chan struct{}), wake: make(chan struct{}, 1), gone: make(chan struct{}),
		pending: map[int64]*pending{}, sessions: map[string]*session{}, listeners: map[*session]bool{}, calls: map[string]int64{}, clients: map[string]clientCount{},
		listCache: map[string]json.RawMessage{}, state: "starting",
	}
	if def.idleTimeout() > 0 { // lazy: started by the first request
		s.asleep, s.state = true, "idle"
	}
	return s
}

// idleTimeout is validated by readConfig: 0 (never stop) for an empty value.
func (d serverDef) idleTimeout() time.Duration {
	t, _ := time.ParseDuration(d.IdleTimeout)
	return t
}

const defaultCallTimeout = "6m" // above run_select's 300 s

// callTimeout is validated by readConfig: the default for an empty value, 0 (no limit) for "0".
func (d serverDef) callTimeout() time.Duration {
	t, _ := time.ParseDuration(cmp.Or(d.CallTimeout, defaultCallTimeout))
	return t
}

// toolError is a tools/call answer the agent reads as a tool failure (a result with isError), not a protocol error.
func toolError(id json.RawMessage, text, modern string) []byte {
	if id == nil {
		id = json.RawMessage("null")
	}
	res := map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": true}
	m := msg{"jsonrpc": v2, "id": id, "result": mustJSON(res)}
	if modern != "" {
		modernResult(m, modern)
	}
	return mustJSON(m)
}

func (s *server) nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *server) logf(format string, a ...any) {
	fmt.Fprintf(s.log, "%s %s\n", time.Now().Format("2006-01-02 15:04:05.000"), fmt.Sprintf(format, a...))
}

// event also records the event in relay.log: the server's own log, filled by its stderr,
// can roll over within a few days and wipe the crash history.
func (s *server) event(format string, a ...any) {
	s.logf(format, a...)
	log.Printf("[%s] %s", s.name, fmt.Sprintf(format, a...))
}

// ---- Small JSON / SSE helpers ----

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // invariant: we only serialize JSON already validated by Unmarshal
	}
	return b
}

func rawInt(n int64) json.RawMessage { return json.RawMessage(strconv.FormatInt(n, 10)) }

func str(raw json.RawMessage) string {
	var v string
	json.Unmarshal(raw, &v)
	return v
}

// key normalizes a JSON-RPC id (1 and "1" stay distinct).
func key(raw json.RawMessage) string {
	var b bytes.Buffer
	json.Compact(&b, raw)
	return b.String()
}

func errorMsg(id json.RawMessage, code int, text string) []byte {
	if id == nil {
		id = json.RawMessage("null")
	}
	return mustJSON(msg{"jsonrpc": v2, "id": id, "error": mustJSON(map[string]any{"code": code, "message": text})})
}

func writeEvent(w http.ResponseWriter, data []byte) {
	fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
	flush(w)
}

// startSSE sends the headers of an event stream.
func startSSE(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
}

// keepaliveEvery spaces the comments that keep an idle event stream from timing out.
const keepaliveEvery = 20 * time.Second

func keepalive(w http.ResponseWriter) {
	io.WriteString(w, ": keepalive\n\n")
	flush(w)
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
