package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// sse serves the legacy HTTP+SSE transport (protocol 2024-11-05) for clients older than Streamable HTTP:
// GET opens the stream and names the endpoint to POST to, and replies come back on that stream.
// Same sessions and same shared child as /mcp.
func (s *server) sse(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		id := newSessionID()
		sess := &session{byOrig: map[string]int64{}, stream: make(chan []byte, 64), sse: r.Context()}
		s.mu.Lock()
		s.sessions[id] = sess
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.sessions, id)
			s.mu.Unlock()
		}()
		stream(w, r, sess.stream, "endpoint", []byte("/servers/"+url.PathEscape(s.name)+"/sse?sessionId="+id))
	case http.MethodPost:
		s.ssePost(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *server) ssePost(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	sess := s.sessions[r.URL.Query().Get("sessionId")]
	s.mu.Unlock()
	if sess == nil || sess.sse == nil {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	m := readMsg(w, r)
	if m == nil {
		return
	}
	method := str(m["method"])
	_, hasID := m["id"]
	// The reply goes to the stream, not to this POST: the request lives as long as the stream.
	r = r.Clone(sess.sse)
	r.Header.Del("Accept") // request() then writes each reply as one JSON message, which out puts on the stream
	out := &streamWriter{ctx: sess.sse, ch: sess.stream, h: http.Header{}}
	switch {
	case method != "initialize" && (!hasID || method == ""):
		s.clientNotification(sess, m, method)
	case method == "ping":
		out.Write(mustJSON(msg{"jsonrpc": v2, "id": m["id"], "result": json.RawMessage(`{}`)}))
	default:
		// initialize too: it may wait for the child to start, and a client can send any number of them.
		s.mu.Lock()
		busy := sess.running >= maxSSERunning
		if !busy {
			sess.running++
		}
		s.mu.Unlock()
		if busy {
			out.Write(errorMsg(m["id"], -32000, fmt.Sprintf("more than %d requests in flight on this SSE session: wait for some to finish", maxSSERunning)))
			break
		}
		go func() {
			if method == "initialize" {
				s.sseInitialize(out, r, m, sess)
			} else {
				s.request(out, r, sess, m, method, false)
			}
			s.mu.Lock()
			sess.running--
			s.mu.Unlock()
		}()
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *server) sseInitialize(out http.ResponseWriter, r *http.Request, m msg, sess *session) {
	reply, ok := s.handshake(r, m, sess)
	var asked struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	json.Unmarshal(m["params"], &asked)
	// A client of these revisions disconnects on any other version. Their messages are a subset of
	// the child's, and old clients ignore the fields they don't know.
	if ok && (asked.ProtocolVersion == "2024-11-05" || asked.ProtocolVersion == "2025-03-26") {
		var resp, result msg
		json.Unmarshal(reply, &resp)
		json.Unmarshal(resp["result"], &result)
		if result != nil { // not an object: writing into the nil map would panic the whole relay
			result["protocolVersion"] = mustJSON(asked.ProtocolVersion)
			resp["result"] = mustJSON(result)
			reply = mustJSON(resp)
		}
	}
	out.Write(reply)
}

// maxSSERunning bounds the goroutines one SSE session can hold: its requests are not tied to a POST.
const maxSSERunning = 32

// streamWriter is the ResponseWriter of a request on a legacy SSE session: each write is one message
// for the session's stream. Unlike notifications, replies wait for room instead of being dropped.
type streamWriter struct {
	ctx context.Context
	ch  chan []byte
	h   http.Header
}

func (sw *streamWriter) Header() http.Header { return sw.h }
func (sw *streamWriter) WriteHeader(int)     {}
func (sw *streamWriter) Write(b []byte) (int, error) {
	select {
	case sw.ch <- bytes.TrimSpace(bytes.Clone(b)): // json.Encoder reuses its buffer
		return len(b), nil
	case <-sw.ctx.Done():
		return 0, sw.ctx.Err()
	}
}
