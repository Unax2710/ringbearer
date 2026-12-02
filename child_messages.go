package main

import (
	"encoding/json"
	"io"
	"strings"
	"time"
)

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
		s.mu.Lock()
		stdin := s.stdin // this child's: if it dies before the answer goes out, its id means nothing to the next one
		s.mu.Unlock()
		// Off the stdout loop: the write can wait for a child blocked writing its stdout, which only this loop drains.
		go s.answerChild(m, method, stdin)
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
// address "its" client: the relay answers ping and refuses the rest. stdin is the asking child's.
func (s *server) answerChild(m msg, method string, stdin io.Writer) {
	if method == "ping" {
		s.writeTo(stdin, mustJSON(msg{"jsonrpc": v2, "id": m["id"], "result": json.RawMessage(`{}`)}))
		return
	}
	s.logf("server request refused: %s", method)
	s.writeTo(stdin, errorMsg(m["id"], -32601, method+" is not available through the shared relay"))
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
	text := ""
	if _, isErr := m["error"]; isErr || result.IsError { // only a failure is read again: a success may be megabytes
		text = errorText(errorMessage(m))
	}
	if _, isErr := m["error"]; !isErr && p.cacheAs != "" {
		s.listCache[p.cacheAs] = m["result"] // legacy shape: modernResult below builds a new value
		if p.cacheAs == "tools/list" {
			// The names come from the decode this read loop always made for readOnly: no second pass over the result.
			ro, names, partial := parseToolList(m["result"])
			s.readOnly = ro
			if !s.removed { // a late answer must not list a removed server again after its removed line
				activity.toolList(s.name, names, len(m["result"]), partial)
			}
		}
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
	p.ch <- delivery{data: mustJSON(m), final: true, code: rpcErr.Code, toolErr: result.IsError, text: text}
}

// maxErrorScan bounds the work spent on an error's text: the child's read loop delivers every client's replies.
const maxErrorScan = 64 << 10

// errorMessage is the message of a JSON-RPC error, or the first text item of an isError result.
// shortcut: a larger failure keeps no text; raise maxErrorScan if real error messages get cut off.
func errorMessage(m msg) string {
	if len(m["error"])+len(m["result"]) > maxErrorScan {
		return ""
	}
	var e struct{ Message string }
	if json.Unmarshal(m["error"], &e) == nil && e.Message != "" {
		return e.Message
	}
	var r struct{ Content []struct{ Type, Text string } }
	json.Unmarshal(m["result"], &r)
	for _, c := range r.Content {
		if c.Type == "text" {
			return c.Text
		}
	}
	return ""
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

// parseToolList reads a tools/list result once: the tools it marks readOnlyHint (the only calls the relay replays),
// the names for the day file (the first maxListedTools, each cut at 128 bytes), and whether more pages follow.
// shortcut: only the first page of a paginated list is read (later tools are never replayed); read every page if a server needs it.
func parseToolList(result json.RawMessage) (map[string]bool, []string, bool) {
	var r struct {
		Tools []struct {
			Name        string
			Annotations struct{ ReadOnlyHint bool }
		}
		NextCursor string
	}
	json.Unmarshal(result, &r)
	ro := map[string]bool{}
	var names []string
	for i, t := range r.Tools {
		if t.Annotations.ReadOnlyHint {
			ro[t.Name] = true
		}
		if i < maxListedTools {
			names = append(names, clip(t.Name, 128))
		}
	}
	return ro, names, r.NextCursor != ""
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
	if kind == "tools" {
		s.readOnly = nil // nothing is replayed until the next list says what is read-only
	}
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
	s.flushHeldLocked(sess) // before data: a held list_changed must not lose the free slot to a newer message
	select {
	case sess.stream <- data:
	default:
		var n struct{ Method string }
		json.Unmarshal(data, &n)
		if strings.HasSuffix(n.Method, "/list_changed") {
			// Dropped, it would leave the client with a stale list until its next reconnect.
			if sess.held == nil {
				sess.held = map[string][]byte{}
			}
			sess.held[n.Method] = data
			return
		}
		s.logf("a session's stream is full, notification dropped")
	}
}

// flushHeldLocked sends the held list_changed notifications the session's stream has room for.
func (s *server) flushHeldLocked(sess *session) {
	for method, data := range sess.held {
		select {
		case sess.stream <- data:
			delete(sess.held, method)
		default:
			return
		}
	}
}
