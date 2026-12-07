package main

import (
	"encoding/json"
	"net/http"
	"time"
)

// Protocol revision 2026-07-28 ("modern": no initialize, no session, the version travels in each request's _meta).
// Children stay legacy (initialized once in pinnedVersion): a child's era is fixed by its first message, and a modern
// child would lose the legacy clients. The relay translates up for modern clients instead.
const (
	modernVersion = "2026-07-28"
	pinnedVersion = "2025-11-25" // the one legacy version every child is initialized in (sharedParams)
	metaVersion   = "io.modelcontextprotocol/protocolVersion"
	metaCaps      = "io.modelcontextprotocol/clientCapabilities"
	metaInfo      = "io.modelcontextprotocol/clientInfo"
)

// legacyVersions are the revisions a client can initialize in: a known one is echoed back to it.
var legacyVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", pinnedVersion}

// supportedVersions is the UnsupportedProtocolVersionError list. The legacy versions are only reachable
// through initialize, not by sending them in _meta.
var supportedVersions = []string{modernVersion, pinnedVersion, "2025-06-18"}

// listenable maps the subscriptions/listen filter fields the relay honors to their notification.
var listenable = map[string]string{
	"toolsListChanged":     "notifications/tools/list_changed",
	"promptsListChanged":   "notifications/prompts/list_changed",
	"resourcesListChanged": "notifications/resources/list_changed",
}

// modern serves a 2026-07-28 request: server/discover and subscriptions/listen locally, anything else
// forwarded to the shared child under an ephemeral session.
// shortcut: MCP-Protocol-Version, Mcp-Method and Mcp-Name are not checked against the body (spec: 400 + -32020
// HeaderMismatch when missing or different); add it if a gateway routes on those headers.
// shortcut: a method the child does not know gets its -32601 error with HTTP 200, not the spec's 404 (SSE headers
// are already sent when the child answers); fix if a client relies on the status.
// shortcut: results carry no _meta serverInfo (a SHOULD); add it if a client displays it per result.
func (s *server) modern(w http.ResponseWriter, r *http.Request, m msg, method string, params, meta msg) {
	if str(meta[metaVersion]) != modernVersion {
		refuseVersion(w, m, meta)
		return
	}
	if _, hasID := m["id"]; !hasID || method == "" {
		w.WriteHeader(http.StatusAccepted) // 2026-07-28 defines no client notification over HTTP: nothing to forward
		return
	}
	// The first client may be modern: the child's legacy initialize is then built from its _meta.
	caps, info := meta[metaCaps], meta[metaInfo]
	// Never registered: it only carries the client's name and maps this request's id for the reply and the cancellation.
	sess := &session{byOrig: map[string]int64{}}
	sess.client, sess.clientVer = clientInfo(info)
	var obj msg
	if json.Unmarshal(caps, &obj) != nil || obj == nil {
		caps = json.RawMessage(`{}`) // missing or not an object: sharedParams pins the version only on an object
	}
	if info == nil {
		info = json.RawMessage(`{"name":"ringbearer","version":"0"}`) // required by a legacy initialize
	}
	s.setInitParams(mustJSON(msg{"capabilities": caps, "clientInfo": info}), modernVersion+" request "+method)
	switch method {
	case "server/discover":
		s.discover(w, r, m, sess)
	case "subscriptions/listen":
		s.listen(w, r, m, params)
	case "ping": // answered here, like a legacy ping: it must not wake an idle child
		resp := msg{"jsonrpc": v2, "id": m["id"], "result": json.RawMessage(`{}`)}
		modernResult(resp, method)
		writeJSON(w, resp)
	default:
		// The child is in a legacy session: it gets a legacy-shaped request.
		delete(meta, metaVersion)
		delete(meta, metaCaps)
		delete(meta, metaInfo)
		if len(meta) == 0 {
			delete(params, "_meta")
		} else {
			params["_meta"] = mustJSON(meta)
		}
		m["params"] = mustJSON(params)
		s.request(w, r, sess, m, method, true)
	}
}

// refuseVersion answers a request whose _meta asks for a version other than 2026-07-28 (and has no legacy session).
func refuseVersion(w http.ResponseWriter, m, meta msg) {
	e := msg{"jsonrpc": v2, "error": mustJSON(map[string]any{"code": -32022, "message": "Unsupported protocol version",
		"data": map[string]any{"supported": supportedVersions, "requested": meta[metaVersion]}})}
	if m["id"] != nil {
		e["id"] = m["id"] // a refused notification gets the error without id (spec: Streamable HTTP, Sending Messages)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	w.Write(mustJSON(e))
}

// discover answers server/discover from the child's cached initialize result.
func (s *server) discover(w http.ResponseWriter, r *http.Request, m msg, sess *session) {
	start := time.Now()
	wake, err := s.waitInit(r.Context())
	if err != nil {
		reply := errorMsg(m["id"], -32000, err.Error())
		w.Header().Set("Content-Type", "application/json")
		w.Write(reply)
		s.record(sess, r, m, "server/discover", start, callEnd{status: "error", code: -32000, bytes: len(reply), text: errorText(err.Error()), wake: wake})
		return
	}
	s.mu.Lock()
	var init msg
	json.Unmarshal(s.initResult, &init)
	extra := s.def.Instructions
	s.calls["server/discover"]++
	s.mu.Unlock()
	if init != nil {
		addInstructions(init, extra)
	}
	result := msg{"resultType": json.RawMessage(`"complete"`), "supportedVersions": mustJSON([]string{modernVersion}),
		"capabilities": init["capabilities"], "_meta": mustJSON(msg{"io.modelcontextprotocol/serverInfo": init["serverInfo"]}),
		// A child restart can change the capabilities: immediately stale, not shared.
		"ttlMs": json.RawMessage("0"), "cacheScope": json.RawMessage(`"private"`)}
	if init["instructions"] != nil {
		result["instructions"] = init["instructions"]
	}
	body := append(mustJSON(msg{"jsonrpc": v2, "id": m["id"], "result": mustJSON(result)}), '\n') // writeJSON's bytes, and its size
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
	s.record(sess, r, m, "server/discover", start, callEnd{status: "ok", bytes: len(body), wake: wake})
}

// listen keeps a subscriptions/listen stream open: the acknowledgement first, then only the requested
// list_changed notifications (the child's own, and those sent after a child restart).
func (s *server) listen(w http.ResponseWriter, r *http.Request, m msg, params msg) {
	var filter map[string]json.RawMessage
	json.Unmarshal(params["notifications"], &filter)
	sess := &session{subID: m["id"], want: map[string]bool{}, stream: make(chan []byte, 64)}
	acked := msg{}
	for field, method := range listenable {
		if string(filter[field]) == "true" {
			sess.want[method] = true
			acked[field] = json.RawMessage("true")
		}
	}
	// shortcut: resourceSubscriptions is not honored (left out of the acknowledgement, as the spec allows): it needs
	// a resources/subscribe on the shared child per URI; add it when a client relies on resource updates.
	s.mu.Lock()
	s.listeners[sess] = true
	s.calls["subscriptions/listen"]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.listeners, sess)
		s.mu.Unlock()
	}()
	// Registered before the acknowledgement so nothing is lost; what arrives meanwhile waits in the
	// stream's buffer, behind the acknowledgement written first.
	stream(w, r, sess.stream, "message", mustJSON(msg{"jsonrpc": v2, "method": mustJSON("notifications/subscriptions/acknowledged"),
		"params": mustJSON(msg{"_meta": subMeta(sess.subID), "notifications": mustJSON(acked)})}), s.flusher(sess), s.gone)
}

func subMeta(id json.RawMessage) json.RawMessage {
	return mustJSON(msg{"io.modelcontextprotocol/subscriptionId": id})
}

// cancelDropped: in 2026-07-28 closing the response stream IS the cancellation. The pending entry goes
// right away, since a child that honors the cancellation never replies.
func (s *server) cancelDropped(sess *session, p *pending) {
	s.mu.Lock()
	id, ok := sess.byOrig[key(p.origID)]
	delete(sess.byOrig, key(p.origID))
	delete(s.pending, id)
	s.mu.Unlock()
	if ok { // not answered meanwhile
		s.write(mustJSON(msg{"jsonrpc": v2, "method": mustJSON("notifications/cancelled"), "params": mustJSON(msg{"requestId": rawInt(id)})}))
	}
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
