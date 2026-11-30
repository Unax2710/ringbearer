package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// msg keeps every JSON-RPC member raw: the relay only touches ids, progress tokens
// and initialize, so unknown methods, extensions and capabilities pass through unchanged.
type msg map[string]json.RawMessage

var v2 = json.RawMessage(`"2.0"`)

type delivery struct {
	data    []byte
	final   bool
	code    int  // final only: JSON-RPC error code, 0 for a result
	toolErr bool // final only: a result with isError
	// final only: the client cancelled it, nothing to send back (MCP: no response to a cancelled request)
	cancelled bool
}

// pending is a request forwarded to the child and not yet answered.
type pending struct {
	sess    *session // nil for the relay's own initialize
	origID  json.RawMessage
	origTok json.RawMessage
	modern  string // method of a 2026-07-28 request, whose result needs the fields that revision requires
	cacheAs string // listCache key of an un-paginated list request, "" otherwise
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
	// From clientInfo (initialize, or 2026-07-28 _meta), for the activity log. Under server.mu.
	client, clientVer string
	sse               context.Context // legacy HTTP+SSE session: lives as long as its GET stream; nil otherwise
	running           int             // requests being served, under server.mu
	// Streamable HTTP session: last request or GET stream end, under server.mu; see expireSessions.
	lastSeen time.Time
}

// sessionTTL is how long an unused Streamable HTTP session is kept. Generous: a purged client only
// re-initializes once (404), but a short value would do that to every client idle over a coffee break.
var sessionTTL = 30 * time.Minute

type server struct {
	name string
	def  serverDef
	log  io.Writer

	wmu sync.Mutex // serializes writes to the child's stdin

	mu         sync.Mutex
	stdin      io.Writer
	kill       func()
	ready      chan struct{} // closed when the current child has answered initialize
	initParams json.RawMessage
	paramsSet  chan struct{} // closed when the first client has supplied its initialize params
	initResult json.RawMessage
	nextID     int64
	pending    map[int64]*pending
	sessions   map[string]*session
	listeners  map[*session]bool          // open 2026-07-28 subscriptions/listen streams
	listCache  map[string]json.RawMessage // method -> last un-paginated list result, served while asleep
	stopped    bool                       // stopped via the admin API
	removed    bool                       // gone from the config: supervise exits and closes the log
	manual     bool                       // restart requested via the admin API, or idle stop: not a crash
	asleep     bool                       // idleTimeout set and no child until the next request
	lastUsed   time.Time                  // last client request (or ready, admin start), for the idle stop
	wake       chan struct{}              // nudges supervise; the flags it re-checks decide, so a stale token is harmless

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
		name: name, def: def, log: logw,
		ready: make(chan struct{}), paramsSet: make(chan struct{}), wake: make(chan struct{}, 1),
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

// ---- Child lifecycle ----

func (s *server) supervise() {
	backoff := time.Second
	for {
		s.mu.Lock()
		for s.removed || s.stopped || s.asleep {
			if s.removed { // reached once the child is gone, so its last lines are logged
				s.mu.Unlock()
				if c, ok := s.log.(io.Closer); ok {
					c.Close()
				}
				return
			}
			s.state = "idle"
			if s.stopped {
				s.state = "stopped"
			}
			s.mu.Unlock()
			<-s.wake
			s.mu.Lock()
		}
		s.mu.Unlock()

		started := time.Now()
		s.runChild()

		s.mu.Lock()
		manual, stopped, giveUp := s.manual, s.stopped, false
		s.manual = false
		if !manual && !stopped {
			s.restarts++
			s.state = "restarting"
			select { // a stale nudge must not cut the backoff short: only a start/restart from now on does
			case <-s.wake:
			default:
			}
			// An idle-stop server that keeps crashing at the maximum backoff with no request for a minute has
			// nobody waiting (waitReady gives up after 60 s): back to sleep instead of restarting for no one.
			// The next request tries again.
			if s.def.idleTimeout() > 0 && backoff >= time.Minute && time.Since(s.lastUsed) > time.Minute {
				s.asleep, giveUp = true, true
			}
		}
		s.mu.Unlock()
		if manual || stopped || giveUp || time.Since(started) > time.Minute {
			backoff = time.Second
		}
		if giveUp {
			s.event("crashing with no client waiting, back to idle")
		}
		if manual || stopped || giveUp {
			continue
		}
		s.event("restarting in %s", backoff)
		select {
		case <-time.After(backoff):
		case <-s.wake: // admin start/restart: now, not after up to 60 s
		}
		backoff = min(2*backoff, time.Minute)
	}
}

func (s *server) runChild() {
	s.mu.Lock()
	def := s.def
	s.mu.Unlock()
	cmd, err := buildCmd(def)
	var stdin io.WriteCloser
	var stdout, stderr io.ReadCloser
	if err == nil {
		stdin, _ = cmd.StdinPipe() // can only fail if Stdin is already set
		stdout, _ = cmd.StdoutPipe()
		stderr, _ = cmd.StderrPipe()
		err = cmd.Start()
	}
	if err != nil {
		s.event("cannot start: %v", err)
		s.mu.Lock()
		s.lastExit = time.Now().Format(time.DateTime) + " cannot start: " + err.Error()
		s.mu.Unlock()
		return
	}
	j := attachJob(cmd.Process)
	kill := j.kill
	dead := make(chan struct{})
	s.mu.Lock()
	s.stdin, s.kill, s.job = stdin, kill, j
	s.pid, s.startedAt = cmd.Process.Pid, time.Now()
	s.state = "starting"
	if s.initParams == nil {
		s.state = "waiting" // initialize waits for the first client, whose capabilities it takes over
	}
	ready, respawn := s.ready, s.initResult != nil
	// stop() or a config change came while s.kill was still nil: they could not reach this child.
	// An admin restart in that window needs nothing: this child is already a fresh one.
	abort := s.removed || s.stopped || !reflect.DeepEqual(s.def, def)
	if abort {
		s.manual = true // not a crash
	}
	s.mu.Unlock()
	s.event("started, pid %d", cmd.Process.Pid)
	if abort {
		kill()
	}

	go s.initialize(ready, dead, respawn)
	if idle := def.idleTimeout(); idle > 0 {
		go s.idleStop(idle, dead)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.copyStderr(stderr) }()
	go func() { defer wg.Done(); s.readLoop(stdout) }()
	wg.Wait()
	err = cmd.Wait()
	kill()
	close(dead)

	s.mu.Lock()
	s.stdin, s.kill, s.job, s.pid = nil, nil, nil, 0
	s.unreadyLocked()
	failed := s.pending
	s.pending = map[int64]*pending{}
	for _, p := range failed {
		if p.sess != nil {
			delete(p.sess.byOrig, key(p.origID))
			// Never replayed: the request may have executed (e.g. a database write).
			p.ch <- delivery{data: errorMsg(p.origID, -32000, fmt.Sprintf("server %s stopped during the request (not replayed)", s.name)), final: true, code: -32000}
		}
	}
	if s.state != "idle" { // only idleStop sets "idle" while a child runs: an idle stop is not an exit to report
		s.lastExit = time.Now().Format(time.DateTime) + " " + exitText(err)
		clear(s.listCache) // crash, restart or stop: the next child may list other things
	}
	s.mu.Unlock()
	s.event("stopped: %s, %d in-flight request(s) failed", exitText(err), len(failed))
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// buildCmd replaces ${VAR} in the command, arguments and env with the relay's
// environment variables: secrets stay out of the config file.
func buildCmd(def serverDef) (*exec.Cmd, error) {
	var missing []string
	expand := func(v string) string {
		return envRef.ReplaceAllStringFunc(v, func(ref string) string {
			name := ref[2 : len(ref)-1]
			val, ok := os.LookupEnv(name)
			if !ok {
				missing = append(missing, name)
			}
			return val
		})
	}
	args := make([]string, len(def.Args))
	for i, a := range def.Args {
		args[i] = expand(a)
	}
	cmd := exec.Command(expand(def.Command), args...)
	cmd.Env = os.Environ()
	for k, v := range def.Env {
		cmd.Env = append(cmd.Env, k+"="+expand(v))
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing environment variable(s): %s", strings.Join(missing, ", "))
	}
	hideWindow(cmd)
	return cmd, nil
}

// idleStop stops the child once no client request has come for idle and none is in flight.
// Open sessions and streams do not keep it alive: the relay keeps them, and the next request
// starts a child re-initialized with the same shared params.
// Warning: a server that keeps state in memory between calls (e.g. plan then apply) loses it
// on an idle stop: keep idleTimeout off for it.
func (s *server) idleStop(idle time.Duration, dead chan struct{}) {
	t := time.NewTicker(idle / 4)
	defer t.Stop()
	for {
		select {
		case <-dead:
			return
		case <-t.C:
		}
		s.mu.Lock()
		if s.kill == nil || s.stopped || s.manual || s.state == "starting" || len(s.pending) > 0 || time.Since(s.lastUsed) < idle {
			s.mu.Unlock()
			continue
		}
		// Same lock as waitReady: a request either came before (lastUsed is fresh) or waits for the next child.
		s.asleep, s.manual, s.state = true, true, "idle"
		s.unreadyLocked()
		kill := s.kill
		s.mu.Unlock()
		s.event("idle, stopped")
		kill()
		return
	}
}

// unreadyLocked makes new requests wait for the next child. If the child was never ready,
// the channel stays the same: the next child will close it for the already waiting requests.
func (s *server) unreadyLocked() {
	select {
	case <-s.ready:
		s.ready = make(chan struct{})
	default:
	}
}

func exitText(err error) string {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return "code 0"
	case errors.As(err, &ee):
		return "code " + strconv.Itoa(ee.ExitCode())
	default:
		return err.Error()
	}
}

func (s *server) copyStderr(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if t := strings.TrimRight(line, "\r\n"); t != "" {
			s.logf("[stderr] %s", t)
		}
		if err != nil {
			return
		}
	}
}

func (s *server) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			s.fromChild(line)
		}
		if err != nil {
			return
		}
	}
}

// initialize initializes the child once, with the first client's params;
// later sessions get the cached result.
func (s *server) initialize(ready, dead chan struct{}, respawn bool) {
	select {
	case <-s.paramsSet:
	case <-dead:
		return
	}
	s.mu.Lock()
	params := s.initParams
	s.state = "starting"
	s.mu.Unlock()

	resp, err := s.call(dead, "initialize", params)
	if err != nil {
		s.event("initialize failed: %v", err)
		s.killChild()
		return
	}
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	json.Unmarshal(resp, &r)
	// A result that is not an object (null, a string...) is a broken server: sessions would get it as their own.
	var result msg
	if json.Unmarshal(r.Result, &result) != nil || result == nil {
		s.event("initialize rejected: error %s, result %s", r.Error, r.Result)
		s.killChild()
		return
	}
	s.write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))

	s.mu.Lock()
	select {
	case <-dead:
		s.mu.Unlock()
		return
	default:
	}
	s.initResult = r.Result
	s.state = "ready"
	s.lastUsed = time.Now() // a slow start must not eat the idle time of the request that woke it
	close(ready)
	s.mu.Unlock()
	s.event("ready")
	// Also after an idle stop: the server may have changed on disk meanwhile, and a re-list is cheap.
	if respawn {
		s.broadcastListChanged(r.Result)
	}
}

// call sends a request from the relay itself to the child.
func (s *server) call(dead chan struct{}, method string, params json.RawMessage) ([]byte, error) {
	p := &pending{ch: make(chan delivery, 1)}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.pending[id] = p
	s.mu.Unlock()
	m := msg{"jsonrpc": v2, "id": rawInt(id), "method": mustJSON(method)}
	if params != nil {
		m["params"] = params
	}
	if err := s.write(mustJSON(m)); err != nil {
		return nil, err
	}
	select {
	case d := <-p.ch:
		return d.data, nil
	case <-dead:
		return nil, errors.New("process stopped")
	case <-time.After(time.Minute):
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, errors.New("no response within 60 s")
	}
}

func (s *server) killChild() {
	s.mu.Lock()
	kill := s.kill
	s.mu.Unlock()
	if kill != nil {
		kill()
	}
}

func (s *server) write(data []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	w := s.stdin
	s.mu.Unlock()
	if w == nil {
		return errors.New("process stopped")
	}
	_, err := w.Write(append(data, '\n'))
	return err
}

// ---- Messages from the child ----

func (s *server) fromChild(line []byte) {
	var m msg
	if err := json.Unmarshal(line, &m); err != nil {
		s.logf("[stdout non JSON] %s", line)
		return
	}
	method := str(m["method"])
	_, hasID := m["id"]
	switch {
	case method != "" && hasID:
		// Off the stdout loop: the write can wait for a child blocked writing its stdout, which only this loop drains.
		go s.answerChild(m, method)
	case method == "notifications/progress":
		s.routeProgress(m)
	case method == "notifications/cancelled":
		// the relay forwards no request from the child: nothing to cancel on the client side
	case method != "":
		s.dropListCache(method)
		s.broadcast(mustJSON(m)) // list_changed, logs, resources/updated: all sessions
	case hasID:
		s.childResponse(m)
	}
}

// answerChild answers requests from the child to the client. A shared child cannot
// address "its" client: the relay answers ping and refuses the rest.
func (s *server) answerChild(m msg, method string) {
	if method == "ping" {
		s.write(mustJSON(msg{"jsonrpc": v2, "id": m["id"], "result": json.RawMessage(`{}`)}))
		return
	}
	s.logf("server request refused: %s", method)
	s.write(errorMsg(m["id"], -32601, method+" is not available through the shared relay"))
}

func (s *server) childResponse(m msg) {
	var id int64
	if json.Unmarshal(m["id"], &id) != nil {
		s.logf("reply with an unknown id: %s", m["id"])
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[id]
	if p == nil {
		return // request abandoned (timed out)
	}
	delete(s.pending, id)
	var result struct {
		IsError bool `json:"isError"` // tool failure: returned as a result, not as a JSON-RPC error
	}
	var rpcErr struct{ Code int }
	json.Unmarshal(m["result"], &result)
	json.Unmarshal(m["error"], &rpcErr)
	if _, isErr := m["error"]; !isErr && p.cacheAs != "" {
		s.listCache[p.cacheAs] = m["result"] // legacy shape: modernResult below builds a new value
	}
	if p.sess != nil { // client requests only: the relay's own initialize is not a client error
		if _, isErr := m["error"]; isErr || result.IsError {
			s.errors++
		}
		s.lastUsed = time.Now() // a long call counts as use until it ends
		delete(p.sess.byOrig, key(p.origID))
		m["id"] = p.origID
	}
	if p.modern != "" {
		modernResult(m, p.modern)
	}
	p.ch <- delivery{data: mustJSON(m), final: true, code: rpcErr.Code, toolErr: result.IsError}
}

// cacheable lists the methods whose 2026-07-28 results must carry ttlMs and cacheScope
// (spec server/utilities/caching; skills extension: skills/list, skills/get, resources/directory/read).
var cacheable = map[string]bool{"tools/list": true, "prompts/list": true, "resources/list": true, "resources/templates/list": true,
	"resources/read": true, "skills/list": true, "skills/get": true, "resources/directory/read": true}

// modernResult adds the result fields a legacy child does not send; fields the child did send are kept.
func modernResult(m msg, method string) {
	var r msg
	if json.Unmarshal(m["result"], &r) != nil || r == nil {
		return // error response
	}
	if r["resultType"] == nil {
		r["resultType"] = json.RawMessage(`"complete"`)
	}
	if str(r["resultType"]) == "complete" && cacheable[method] {
		// The relay cannot know how long the child's answer stays valid: immediately stale, not shared.
		if r["ttlMs"] == nil {
			r["ttlMs"] = json.RawMessage("0")
		}
		if r["cacheScope"] == nil {
			r["cacheScope"] = json.RawMessage(`"private"`)
		}
	}
	m["result"] = mustJSON(r)
}

// listMethods are the list requests an idle server answers from its child's last result, so a client
// listing does not start it. skills/list is only cached once the child answered it, i.e. has the skills extension.
var listMethods = map[string]bool{"tools/list": true, "prompts/list": true, "resources/list": true,
	"resources/templates/list": true, "skills/list": true}

// listKey returns the listCache key of an un-paginated list request, "" otherwise.
func listKey(m msg, method string) string {
	var params msg
	json.Unmarshal(m["params"], &params)
	if !listMethods[method] || params["cursor"] != nil {
		return ""
	}
	return method
}

// dropListCache forgets a list the child said changed: the next request goes to the child.
func (s *server) dropListCache(notification string) {
	kind, ok := strings.CutSuffix(strings.TrimPrefix(notification, "notifications/"), "/list_changed")
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.listCache, kind+"/list")
	if kind == "resources" {
		delete(s.listCache, "resources/templates/list")
	}
}

// cachedList returns the cached result of a list request while the server is asleep, nil otherwise.
func (s *server) cachedList(m msg, method string) json.RawMessage {
	k := listKey(m, method)
	s.mu.Lock()
	defer s.mu.Unlock()
	if k == "" || !s.asleep || s.stopped || s.listCache[k] == nil {
		return nil
	}
	s.count(method, m)
	return s.listCache[k]
}

func (s *server) routeProgress(m msg) {
	var params msg
	var id int64
	if json.Unmarshal(m["params"], &params) != nil || json.Unmarshal(params["progressToken"], &id) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[id]
	if p == nil || p.sess == nil {
		return
	}
	params["progressToken"] = p.origTok
	m["params"] = mustJSON(params)
	if len(p.ch) < cap(p.ch)-1 {
		p.ch <- delivery{data: mustJSON(m)}
	}
}

func (s *server) broadcastListChanged(result json.RawMessage) {
	var r struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	json.Unmarshal(result, &r)
	for _, k := range []string{"tools", "prompts", "resources"} {
		if r.Capabilities[k] != nil {
			s.broadcast([]byte(`{"jsonrpc":"2.0","method":"notifications/` + k + `/list_changed"}`))
		}
	}
}

func (s *server) broadcast(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		s.toStreamLocked(sess, data)
	}
	for sess := range s.listeners {
		s.toStreamLocked(sess, data)
	}
}

func (s *server) toStreamLocked(sess *session, data []byte) {
	if sess.stream == nil {
		return // no GET stream open: the spec allows not delivering
	}
	if sess.subID != nil {
		// A listen stream gets only the notification types it asked for, tagged with its subscription.
		var n msg
		json.Unmarshal(data, &n)
		if !sess.want[str(n["method"])] {
			return
		}
		n["params"] = mustJSON(msg{"_meta": subMeta(sess.subID)})
		data = mustJSON(n)
	}
	select {
	case sess.stream <- data:
	default:
		s.logf("a session's stream is full, notification dropped")
	}
}

// ---- HTTP (Streamable HTTP) ----

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.post(w, r)
	case http.MethodGet:
		s.get(w, r)
	case http.MethodDelete:
		if s.session(r) != nil {
			s.mu.Lock()
			delete(s.sessions, r.Header.Get("Mcp-Session-Id"))
			s.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// session returns the Streamable HTTP session of a /mcp request. A legacy SSE session is not one: its stream
// belongs to its own GET, which a /mcp GET must not replace.
func (s *server) session(r *http.Request) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[r.Header.Get("Mcp-Session-Id")]; sess != nil && sess.sse == nil {
		sess.lastSeen = time.Now()
		return sess
	}
	return nil
}

// expireSessions forgets the Streamable HTTP sessions unused for sessionTTL, with no GET stream open and no
// request in flight: a client that never sends DELETE would keep them forever. Its next request gets 404 and
// opens a new session (MCP spec). Legacy SSE sessions end with their GET stream.
func (s *server) expireSessions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sess := range s.sessions {
		if sess.sse == nil && sess.stream == nil && sess.running == 0 && time.Since(sess.lastSeen) > sessionTTL {
			delete(s.sessions, id)
			s.logf("Streamable HTTP session expired after %s unused: its client gets 404 and initializes again", sessionTTL)
		}
	}
}

// readMsg reads the JSON-RPC message of a POST; on failure it has answered 400 and returns nil.
func readMsg(w http.ResponseWriter, r *http.Request) msg {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil
	}
	body = bytes.TrimSpace(body)
	// shortcut: JSON-RPC batches (removed from MCP in 2025-06-18) are refused; add support if a client still sends them.
	if len(body) > 0 && body[0] == '[' {
		http.Error(w, "JSON-RPC batch not supported", http.StatusBadRequest)
		return nil
	}
	var m msg
	if err := json.Unmarshal(body, &m); err != nil || m == nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return nil
	}
	return m
}

func (s *server) post(w http.ResponseWriter, r *http.Request) {
	m := readMsg(w, r)
	if m == nil {
		return
	}
	method := str(m["method"])
	_, hasID := m["id"]
	if method == "initialize" {
		s.initializeSession(w, r, m)
		return
	}
	// 2026-07-28 has no session: a request carrying that version in _meta is served sessionless, whatever
	// Mcp-Session-Id says. Another version in _meta goes the modern way (-32022) only without a valid
	// session: a legacy SDK may also put its version there.
	var params, meta msg
	json.Unmarshal(m["params"], &params)
	json.Unmarshal(params["_meta"], &meta)
	sess := s.session(r)
	if meta[metaVersion] != nil && (str(meta[metaVersion]) == modernVersion || sess == nil) {
		s.modern(w, r, m, method, params, meta)
		return
	}
	if sess == nil {
		// 404: the client opens a new session (e.g. after a relay restart)
		s.logf("request without a valid session refused: %s (protocol %q)", method, r.Header.Get("Mcp-Protocol-Version"))
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	s.mu.Lock()
	sess.running++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		sess.running--
		sess.lastSeen = time.Now() // a long request counts as use until it ends
		s.mu.Unlock()
	}()
	switch {
	case !hasID || method == "":
		s.clientNotification(sess, m, method)
		w.WriteHeader(http.StatusAccepted)
	case method == "ping":
		writeJSON(w, msg{"jsonrpc": v2, "id": m["id"], "result": json.RawMessage(`{}`)})
	default:
		s.request(w, r, sess, m, method, false)
	}
}

func (s *server) initializeSession(w http.ResponseWriter, r *http.Request, m msg) {
	sess := &session{byOrig: map[string]int64{}, lastSeen: time.Now()}
	reply, ok := s.handshake(r, m, sess)
	if ok {
		id := newSessionID()
		s.mu.Lock()
		s.sessions[id] = sess
		s.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", id)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(reply)
}

// handshake answers an initialize for sess with the child's (cached) initialize result, or an error (ok false).
func (s *server) handshake(r *http.Request, m msg, sess *session) (reply []byte, ok bool) {
	start := time.Now()
	var asked struct {
		ProtocolVersion string          `json:"protocolVersion"`
		ClientInfo      json.RawMessage `json:"clientInfo"`
	}
	json.Unmarshal(m["params"], &asked)
	client, ver := clientInfo(asked.ClientInfo)
	s.mu.Lock()
	sess.client, sess.clientVer = client, ver
	s.mu.Unlock()
	s.setInitParams(m["params"], fmt.Sprintf("HTTP protocol %q", r.Header.Get("Mcp-Protocol-Version")))
	if err := s.waitInit(r.Context()); err != nil {
		s.record(sess, r, m, "initialize", start, "error", -32000)
		return errorMsg(m["id"], -32000, err.Error()), false
	}
	s.mu.Lock()
	result := s.initResult
	s.calls["initialize"]++
	s.mu.Unlock()
	// The child is pinned to one version (sharedParams): a client of another known revision gets its own back, or it
	// may disconnect. Their messages are a subset of the child's, and old clients ignore the fields they don't know.
	if slices.Contains(legacyVersions, asked.ProtocolVersion) {
		var res msg
		json.Unmarshal(result, &res)
		if res != nil { // initialize refuses a non-object result, but a nil map here would panic the whole relay
			res["protocolVersion"] = mustJSON(asked.ProtocolVersion)
			result = mustJSON(res)
		}
	}
	s.logf("new session, requested protocol %s", asked.ProtocolVersion)
	s.record(sess, r, m, "initialize", start, "ok", 0)
	return mustJSON(msg{"jsonrpc": v2, "id": m["id"], "result": result}), true
}

func newSessionID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// setInitParams keeps the first client's params to initialize the child (once for all clients).
func (s *server) setInitParams(params json.RawMessage, origin string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.initParams == nil {
		s.initParams = sharedParams(params)
		close(s.paramsSet)
		s.logf("initialize params retained: %s (%s)", s.initParams, origin)
	}
}

// sharedParams strips client capabilities specific to ONE client: a shared child that asked for
// roots/list would get the folder of a single session (a file server would lock itself into it).
func sharedParams(raw json.RawMessage) json.RawMessage {
	var params, caps msg
	if json.Unmarshal(raw, &params) != nil || json.Unmarshal(params["capabilities"], &caps) != nil {
		return raw
	}
	delete(caps, "roots")
	delete(caps, "sampling")
	delete(caps, "elicitation")
	params["capabilities"] = mustJSON(caps)
	// The child is initialized once for everyone: we pin a version that all of Claude Code's modes
	// accept, instead of the first client's version.
	// 2026-07-28 clients are translated up by the relay (see modern): the child stays in legacy mode.
	// shortcut: pinned version; make it configurable if a child requires a newer legacy version.
	params["protocolVersion"] = json.RawMessage(`"2025-11-25"`)
	return mustJSON(params)
}

func (s *server) clientNotification(sess *session, m msg, method string) {
	switch method {
	case "", "notifications/initialized":
		// reply to a child request (never forwarded) or child already initialized by the relay
		return
	case "notifications/cancelled":
		var params msg
		json.Unmarshal(m["params"], &params)
		s.mu.Lock()
		id, ok := sess.byOrig[key(params["requestId"])]
		// A child that honors the cancellation never replies: nothing else would release the request,
		// not even the end of a Streamable HTTP POST (a dropped connection is not a cancellation).
		if p := s.pending[id]; ok && p != nil {
			delete(s.pending, id)
			delete(sess.byOrig, key(params["requestId"]))
			p.ch <- delivery{final: true, cancelled: true}
		}
		s.mu.Unlock()
		if !ok {
			return
		}
		params["requestId"] = rawInt(id)
		m["params"] = mustJSON(params)
	}
	s.write(mustJSON(m)) // child stopped: nothing to notify, error ignored
}

func (s *server) request(w http.ResponseWriter, r *http.Request, sess *session, m msg, method string, modern bool) {
	start := time.Now()
	if res := s.cachedList(m, method); res != nil {
		resp := msg{"jsonrpc": v2, "id": m["id"], "result": res}
		if modern {
			modernResult(resp, method)
		}
		writeJSON(w, resp)
		s.record(sess, r, m, method, start, "ok", 0)
		return
	}
	p, err := s.forward(r.Context(), sess, m, method, modern)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Write(errorMsg(m["id"], -32000, err.Error()))
		s.record(sess, r, m, method, start, "error", -32000)
		return
	}
	sse := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flush(w)
	}
	keep := time.NewTicker(20 * time.Second) // keeps long requests alive (run_select up to 300 s)
	defer keep.Stop()
	for {
		select {
		case d := <-p.ch:
			switch {
			case d.cancelled:
				if !sse {
					w.WriteHeader(http.StatusAccepted) // no JSON-RPC body follows: not an empty 200
				}
				s.record(sess, r, m, method, start, "cancelled", 0)
				return
			case sse:
				writeEvent(w, d.data)
			case d.final:
				w.Header().Set("Content-Type", "application/json")
				w.Write(d.data)
			default:
				s.mu.Lock()
				s.toStreamLocked(sess, d.data)
				s.mu.Unlock()
			}
			if d.final {
				status, code := outcome(d)
				s.record(sess, r, m, method, start, status, code)
				return
			}
		case <-keep.C:
			if sse {
				io.WriteString(w, ": keepalive\n\n")
				flush(w)
			}
		case <-r.Context().Done():
			s.record(sess, r, m, method, start, "cancelled", 0)
			if modern {
				s.cancelDropped(sess, p)
			}
			// Legacy: a dropped connection is not a cancellation (MCP spec): the child finishes, its reply is ignored.
			return
		}
	}
}

func (s *server) forward(ctx context.Context, sess *session, m msg, method string, modern bool) (*pending, error) {
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	p := &pending{sess: sess, origID: m["id"], cacheAs: listKey(m, method), ch: make(chan delivery, 32)}
	if modern {
		p.modern = method
	}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	p.origTok = rewriteProgressToken(m, id)
	m["id"] = rawInt(id)
	s.pending[id] = p
	sess.byOrig[key(p.origID)] = id
	s.count(method, m)
	s.mu.Unlock()
	if err := s.write(mustJSON(m)); err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		delete(sess.byOrig, key(p.origID))
		s.mu.Unlock()
		return nil, fmt.Errorf("server %s unavailable: %v", s.name, err)
	}
	return p, nil
}

// rewriteProgressToken replaces the client's progress token with the relay id: two sessions
// may use the same token. Returns the original token, nil if there is none.
func rewriteProgressToken(m msg, id int64) json.RawMessage {
	var params, meta msg
	if json.Unmarshal(m["params"], &params) != nil || json.Unmarshal(params["_meta"], &meta) != nil || meta["progressToken"] == nil {
		return nil
	}
	orig := meta["progressToken"]
	meta["progressToken"] = rawInt(id)
	params["_meta"] = mustJSON(meta)
	m["params"] = mustJSON(params)
	return orig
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

// waitInit is waitReady for initialize and server/discover, which only need the child's initialize result:
// while asleep the cached one answers them, so every new client session does not wake every idle server.
// The very first start (no cached result yet) still wakes the child.
func (s *server) waitInit(ctx context.Context) error {
	s.mu.Lock()
	cached := s.asleep && !s.stopped && s.initResult != nil
	s.mu.Unlock()
	if cached {
		return nil
	}
	return s.waitReady(ctx)
}

// waitReady is where every client request reaches the child: it wakes an idle server.
// Pings (legacy and 2026-07-28) are answered by the relay and never come here: they neither wake nor keep a child alive.
func (s *server) waitReady(ctx context.Context) error {
	s.mu.Lock()
	ready, stopped, woken := s.ready, s.stopped, s.asleep && !s.stopped
	s.lastUsed = time.Now()
	if woken {
		s.asleep = false // only this request starts the child; the others wait for the same ready
	}
	s.mu.Unlock()
	if stopped {
		return fmt.Errorf("server %s stopped (maintenance)", s.name)
	}
	if woken {
		s.event("woken by a request")
		s.nudge()
	}
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Minute):
		return fmt.Errorf("server %s not ready after 60 s", s.name)
	}
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	ch := make(chan []byte, 64)
	s.mu.Lock()
	sess.stream = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if sess.stream == ch {
			sess.stream = nil
		}
		sess.lastSeen = time.Now()
		s.mu.Unlock()
	}()
	stream(w, r, ch, "", nil)
}

// stream writes an SSE stream: first as a firstEvent event (if any), then what arrives on ch, until the client leaves.
func stream(w http.ResponseWriter, r *http.Request, ch chan []byte, firstEvent string, first []byte) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if first != nil {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", firstEvent, first)
	}
	flush(w)
	keep := time.NewTicker(20 * time.Second)
	defer keep.Stop()
	for {
		select {
		case d := <-ch:
			writeEvent(w, d)
		case <-keep.C:
			io.WriteString(w, ": keepalive\n\n")
			flush(w)
		case <-r.Context().Done():
			return
		}
	}
}

// ---- Admin ----

func (s *server) stop() {
	s.mu.Lock()
	s.stopped = true
	s.state = "stopped"
	kill := s.kill
	s.unreadyLocked()
	s.mu.Unlock()
	s.event("stop requested")
	if kill != nil {
		kill()
	}
}

// remove stops the server for good. It does not wait for supervise: the caller holds the registry lock.
func (s *server) remove() {
	s.mu.Lock()
	s.removed = true
	s.mu.Unlock()
	s.stop()
	s.nudge() // supervise may be waiting with no child to kill
}

func (s *server) start() {
	s.mu.Lock()
	if s.removed { // a dashboard start racing with the removal must not revive a server nobody supervises
		s.mu.Unlock()
		return
	}
	s.stopped, s.asleep, s.lastUsed = false, false, time.Now()
	s.mu.Unlock()
	s.event("start requested")
	s.nudge()
}

func (s *server) restart() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		s.start()
		return
	}
	kill := s.kill
	if kill != nil {
		s.manual = true
		s.unreadyLocked()
	}
	s.mu.Unlock()
	s.event("restart requested")
	if kill != nil {
		kill()
	} else {
		s.nudge() // in a crash backoff: now; asleep: stays asleep, the next request uses the new definition
	}
}

type serverStatus struct {
	Name        string                 `json:"name"`
	State       string                 `json:"state"`
	IdleTimeout string                 `json:"idleTimeout,omitempty"`
	Pid         int                    `json:"pid,omitempty"`
	Uptime      string                 `json:"uptime,omitempty"`
	Restarts    int                    `json:"restarts"`
	LastExit    string                 `json:"lastExit,omitempty"`
	Sessions    int                    `json:"sessions"`
	InFlight    int                    `json:"inFlight"`
	Errors      int64                  `json:"errors"`
	MemoryMB    float64                `json:"memoryMB"` // working set of the server's whole process tree
	CPU         float64                `json:"cpuPercent"`
	Calls       map[string]int64       `json:"calls"`
	Clients     map[string]clientCount `json:"clients"` // by clientInfo name (or User-Agent): calls and errors
}

// status must never expose serverDef: env may contain secrets.
func (s *server) status() serverStatus {
	// usage() may exec ps (macOS): keep it outside s.mu so request routing is not blocked.
	s.mu.Lock()
	j := s.job
	s.mu.Unlock()
	var mem uint64
	var cpu time.Duration
	if j != nil {
		mem, cpu = j.usage()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 2026-07-28 clients have no session: their open listen streams are what shows them connected.
	st := serverStatus{Name: s.name, State: s.state, Pid: s.pid, Restarts: s.restarts, LastExit: s.lastExit,
		Sessions: len(s.sessions) + len(s.listeners), InFlight: len(s.pending), Errors: s.errors, Calls: map[string]int64{}, Clients: map[string]clientCount{}}
	if s.pid != 0 {
		st.Uptime = time.Since(s.startedAt).Round(time.Second).String()
	}
	if j != nil && j == s.job { // the child may have been replaced while usage() ran unlocked
		now := time.Now()
		prevCPU, prevAt := s.lastCPU, s.lastSample
		if prevAt.Before(s.startedAt) || cpu < prevCPU { // new child: average since its start
			prevCPU, prevAt, s.cpuPct = 0, s.startedAt, 0
		}
		// Samples closer than 1 s (two dashboards, an admin POST then a poll) would be noise: keep the last value.
		if el := now.Sub(prevAt); el >= time.Second {
			s.cpuPct = round1(100 * float64(cpu-prevCPU) / float64(el) / float64(runtime.NumCPU()))
			s.lastCPU, s.lastSample = cpu, now
		}
		st.CPU = s.cpuPct
		st.MemoryMB = round1(float64(mem) / (1 << 20))
	}
	if s.def.idleTimeout() > 0 {
		st.IdleTimeout = s.def.IdleTimeout
	}
	for k, v := range s.calls {
		st.Calls[k] = v
	}
	for k, v := range s.clients {
		st.Clients[k] = v
	}
	return st
}

// setDef replaces the definition and reports whether it changed.
func (s *server) setDef(def serverDef) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reflect.DeepEqual(s.def, def) {
		return false
	}
	s.def = def
	clear(s.listCache) // another command or version may list other tools
	if def.idleTimeout() == 0 {
		s.asleep = false // idle stop turned off: run again (the caller restarts, which nudges)
	}
	return true
}

func (s *server) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }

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

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
