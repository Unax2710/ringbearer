package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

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
	id := newSessionID() // before the handshake: its activity record carries the session
	sess := &session{byOrig: map[string]int64{}, lastSeen: time.Now(), hash: sessionHash(id)}
	reply, ok := s.handshake(r, m, sess)
	if ok {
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
	wake, err := s.waitInit(r.Context())
	if err != nil {
		reply = errorMsg(m["id"], -32000, err.Error())
		s.record(sess, r, m, "initialize", start, callEnd{status: "error", code: -32000, bytes: len(reply), text: errorText(err.Error()), wake: wake})
		return reply, false
	}
	s.mu.Lock()
	result, extra := s.initResult, s.def.Instructions
	s.calls["initialize"]++
	s.mu.Unlock()
	// The child is pinned to one version (sharedParams): a client of another known revision gets its own back, or it
	// may disconnect. Their messages are a subset of the child's, and old clients ignore the fields they don't know.
	if legacy := slices.Contains(legacyVersions, asked.ProtocolVersion); legacy || extra != "" {
		var res msg
		json.Unmarshal(result, &res)
		if res != nil { // initialize refuses a non-object result, but a nil map here would panic the whole relay
			if legacy {
				res["protocolVersion"] = mustJSON(asked.ProtocolVersion)
			}
			addInstructions(res, extra)
			result = mustJSON(res)
		}
	}
	s.logf("new session, requested protocol %s", asked.ProtocolVersion)
	reply = mustJSON(msg{"jsonrpc": v2, "id": m["id"], "result": result})
	s.record(sess, r, m, "initialize", start, callEnd{status: "ok", bytes: len(reply), wake: wake})
	return reply, true
}

// addInstructions appends the config's instructions to the server's own (an initialize or discover result), never replacing them.
func addInstructions(res msg, extra string) {
	if extra == "" {
		return
	}
	var own string
	if raw := res["instructions"]; raw != nil && json.Unmarshal(raw, &own) != nil {
		return // not a string: the server's value is left as it is, never replaced
	}
	if own = strings.TrimRight(own, " \t\r\n"); own != "" { // a server text ending in a newline still gets one blank line
		extra = own + "\n\n" + extra
	}
	res["instructions"] = mustJSON(extra)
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
	params["protocolVersion"] = mustJSON(pinnedVersion)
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
		if method == "tools/list" {
			res = s.withIntent(res) // not in the cache: turning intent off needs no restart
		}
		resp := msg{"jsonrpc": v2, "id": m["id"], "result": res}
		if modern {
			modernResult(resp, method)
		}
		body := append(mustJSON(resp), '\n') // writeJSON's bytes, and its size for the activity log
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
		s.record(sess, r, m, method, start, callEnd{status: "ok", bytes: len(body), cached: true})
		return
	}
	intent := ""
	if method == "tools/call" {
		intent = s.takeIntent(m) // before the clone: a replay sends the call without it too
	}
	rec := func(m msg, e callEnd) {
		e.intent = intent
		s.record(sess, r, m, method, start, e)
	}
	orig := maps.Clone(m) // forward rewrites the id and progress token: a replay starts again from the client's message
	// mm: the method a 2026-07-28 client's result needs its fields for.
	mm := ""
	if modern {
		mm = method
	}
	// wake is the first forward's: a replay does not wake the server again.
	p, wake, err := s.forward(r.Context(), sess, m, method, modern, true)
	if err != nil {
		reply, end := errorMsg(orig["id"], -32000, err.Error()), callEnd{status: "error", code: -32000}
		if method == "tools/call" { // a server stopped for maintenance, not ready or gone: the agent reads it as a tool failure
			reply, end = toolError(orig["id"], err.Error(), mm), callEnd{status: "tool error"}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(reply)
		end.bytes, end.text, end.wake = len(reply), errorText(err.Error()), wake
		rec(m, end)
		return
	}
	replayed := false
	// A tools/call waits callTimeout at most, from its start (a replay starts it again); progress does not extend it.
	var expired <-chan time.Time
	var timer *time.Timer
	s.mu.Lock()
	limit, label := s.def.callTimeout(), cmp.Or(s.def.CallTimeout, defaultCallTimeout)
	s.mu.Unlock()
	if method == "tools/call" && limit > 0 {
		timer = time.NewTimer(limit)
		defer timer.Stop()
		expired = timer.C
	}
	sse := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	if sse {
		startSSE(w)
		flush(w)
	}
	keep := time.NewTicker(keepaliveEvery) // keeps long requests alive (run_select up to 300 s)
	defer keep.Stop()
	for {
		select {
		case d := <-p.ch:
			if d.stopped && replayed {
				text := fmt.Sprintf("server %s stopped during the request, again after one replay", s.name)
				d.data, d.text = errorMsg(orig["id"], -32000, text), errorText(text)
				if d.toolErr { // the first death answered isError (tools/call): so does this one
					d.data = toolError(orig["id"], text, mm)
				}
			} else if d.stopped && s.replayable(method, orig) {
				// One replay on the restarted child, shown in the activity: the client gets the answer without a new turn.
				replayed = true
				rec(orig, callEnd{status: "replayed", code: d.code})
				s.event("stopped during the read-only call %s: replayed once", toolName(orig))
				if p, _, err = s.forward(r.Context(), sess, maps.Clone(orig), method, modern, false); err == nil {
					if timer != nil {
						timer.Reset(limit)
					}
					continue
				}
				d = delivery{data: errorMsg(orig["id"], -32000, err.Error()), final: true, code: -32000, text: errorText(err.Error())}
				if method == "tools/call" {
					d = delivery{data: toolError(orig["id"], err.Error(), mm), final: true, toolErr: true, text: errorText(err.Error())}
				}
			}
			var opt []optCount // before the write and outcome: the activity sizes what the client gets
			if d.final && !d.cancelled && !d.stopped && d.code == 0 && !d.toolErr && method == "tools/call" {
				d.data, opt = s.optimize(d.data, toolName(orig), localClient(r))
			}
			if d.final && !d.stopped && d.code == 0 && method == "tools/list" {
				var res msg
				if json.Unmarshal(d.data, &res) == nil && res["result"] != nil {
					res["result"] = s.withIntent(res["result"])
					d.data = mustJSON(res)
				}
			}
			switch {
			case d.cancelled:
				if !sse {
					w.WriteHeader(http.StatusAccepted) // no JSON-RPC body follows: not an empty 200
				}
				rec(m, callEnd{status: "cancelled", wake: wake})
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
				e := outcome(d)
				e.wake, e.opt = wake, opt
				rec(m, e)
				return
			}
		case <-keep.C:
			if sse {
				keepalive(w)
			}
		case <-expired: // a timer fires once; kept armed so a replay, which resets it, is still limited
			text := fmt.Sprintf("server %s: no response within %s (callTimeout), call cancelled", s.name, label)
			s.mu.Lock()
			id, ok := sess.byOrig[key(orig["id"])]
			if ok && s.pending[id] == p { // not answered meanwhile: an answer, if any, is already in p.ch
				delete(s.pending, id)
				delete(sess.byOrig, key(orig["id"]))
				s.errors++
				p.ch <- delivery{data: toolError(orig["id"], text, mm), final: true, toolErr: true, text: errorText(text)}
			} else {
				ok = false
			}
			s.mu.Unlock()
			if ok { // the child may stop working on it; a late answer finds no pending request and is dropped
				s.write(mustJSON(msg{"jsonrpc": v2, "method": json.RawMessage(`"notifications/cancelled"`),
					"params": mustJSON(msg{"requestId": rawInt(id), "reason": json.RawMessage(`"callTimeout"`)})}))
				s.event("%s timed out after %s: cancelled", toolName(orig), limit)
			}
		case <-r.Context().Done():
			rec(m, callEnd{status: "cancelled", wake: wake})
			if modern {
				s.cancelDropped(sess, p)
			}
			// Legacy: a dropped connection is not a cancellation (MCP spec): the child finishes, its reply is ignored.
			return
		}
	}
}

// replayable: a call of a tool that says it changes nothing (readOnlyHint), on a server still configured and not stopped.
func (s *server) replayable(method string, m msg) bool {
	if method != "tools/call" {
		return false
	}
	name := toolName(m)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readOnly[name] && !s.stopped && !s.removed
}

func toolName(m msg) string {
	var p struct {
		Name string `json:"name"`
	}
	json.Unmarshal(m["params"], &p)
	return clip(p.Name, 128)
}

// forward sends a client request to the child. count is false for a replay: the call was counted when first sent.
// wake is the wait for the child when this request woke it, even when forward fails.
func (s *server) forward(ctx context.Context, sess *session, m msg, method string, modern, count bool) (p *pending, wake time.Duration, err error) {
	wake, err = s.waitReady(ctx)
	if err != nil {
		return nil, wake, err
	}
	p = &pending{sess: sess, origID: m["id"], cacheAs: listKey(m, method), sent: time.Now(), tool: method == "tools/call", ch: make(chan delivery, 32)}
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
	if count {
		s.count(method, m)
	}
	s.mu.Unlock()
	if err := s.write(mustJSON(m)); err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		delete(sess.byOrig, key(p.origID))
		s.mu.Unlock()
		return nil, wake, fmt.Errorf("server %s unavailable: %v", s.name, err)
	}
	return p, wake, nil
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

// waitInit is waitReady for initialize and server/discover, which only need the child's initialize result:
// while asleep the cached one answers them, so every new client session does not wake every idle server.
// The very first start (no cached result yet) still wakes the child.
func (s *server) waitInit(ctx context.Context) (time.Duration, error) {
	s.mu.Lock()
	cached := s.asleep && !s.stopped && s.initResult != nil && !s.initStale
	s.mu.Unlock()
	if cached {
		return 0, nil
	}
	return s.waitReady(ctx)
}

// waitReady is where every client request reaches the child: it wakes an idle server.
// Pings (legacy and 2026-07-28) are answered by the relay and never come here: they neither wake nor keep a child alive.
// It returns the wait for the child when this request woke it, 0 otherwise: the others did not cause it.
func (s *server) waitReady(ctx context.Context) (time.Duration, error) {
	s.mu.Lock()
	ready, stopped, woken := s.ready, s.stopped, s.asleep && !s.stopped
	s.lastUsed = time.Now()
	asked := s.lastUsed
	if woken {
		s.asleep = false // only this request starts the child; the others wait for the same ready
	}
	s.mu.Unlock()
	if stopped {
		return 0, fmt.Errorf("server %s stopped (maintenance)", s.name)
	}
	if woken {
		s.event("woken by a request")
		activity.event(s.name, "wake", "")
		s.nudge()
	}
	var err error
	select {
	case <-ready:
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(time.Minute):
		err = fmt.Errorf("server %s not ready after 60 s", s.name)
	}
	if !woken {
		return 0, err
	}
	return time.Since(asked), err // also on a failed wake: that wait is what the activity must show
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	ch, end := make(chan []byte, 64), make(chan struct{})
	s.mu.Lock()
	// The newest GET wins and the older one ends: refusing it would lock out a client back from a
	// connection that died without a FIN (sleep, Wi-Fi change) until TCP notices.
	if sess.stream != nil {
		close(sess.streamEnd)
	}
	sess.stream, sess.streamEnd = ch, end
	s.flushHeldLocked(sess)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if sess.stream == ch {
			sess.stream = nil
		}
		sess.lastSeen = time.Now()
		s.mu.Unlock()
	}()
	stop := make(chan struct{})
	go func() {
		select {
		case <-s.gone:
		case <-end:
		case <-r.Context().Done():
			return
		}
		close(stop)
	}()
	stream(w, r, ch, "", nil, s.flusher(sess), stop)
}

// flusher returns stream's freed callback for sess: its held list_changed notifications go first.
func (s *server) flusher(sess *session) func() {
	return func() {
		s.mu.Lock()
		s.flushHeldLocked(sess)
		s.mu.Unlock()
	}
}

// stream writes an SSE stream: first as a firstEvent event (if any), then what arrives on ch, until the client leaves.
// freed, if not nil, is called each time an event leaves ch. Once gone is closed, it sends what ch holds and ends.
func stream(w http.ResponseWriter, r *http.Request, ch chan []byte, firstEvent string, first []byte, freed func(), gone <-chan struct{}) {
	startSSE(w)
	if first != nil {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", firstEvent, first)
	}
	flush(w)
	keep := time.NewTicker(keepaliveEvery)
	defer keep.Stop()
	for {
		select {
		case d := <-ch:
			writeEvent(w, d)
			if freed != nil {
				freed()
			}
		case <-keep.C:
			keepalive(w)
		case <-r.Context().Done():
			return
		case <-gone:
			// Queued first: a server disabled in the config has just told its sessions that its lists changed.
			// Then, once there is room, a list_changed that was held back by a full stream.
			for held := freed == nil; ; {
				select {
				case d := <-ch:
					writeEvent(w, d)
				default:
					if held {
						return
					}
					freed()
					held = true
				}
			}
		}
	}
}
