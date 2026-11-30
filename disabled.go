package main

import (
	"encoding/json"
	"net/http"
	"slices"
)

var legacyVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}

// emptyLists: a server that was running when it got disabled told its sessions that its lists changed (apply);
// they re-list whatever it had, and get nothing.
var emptyLists = map[string]json.RawMessage{"tools/list": json.RawMessage(`{"tools":[]}`), "prompts/list": json.RawMessage(`{"prompts":[]}`),
	"resources/list": json.RawMessage(`{"resources":[]}`), "resources/templates/list": json.RawMessage(`{"resourceTemplates":[]}`)}

// serveDisabled answers /servers/<name>/mcp for a server that relay.json keeps with "enabled": false: a valid MCP
// server with no tools, so a client shows it connected and empty instead of failed, and nothing of it reaches the
// model. No child and no session table: any Mcp-Session-Id is accepted, so a client connected before the server
// was disabled keeps going. Once enabled again, the real server answers 404 to the stub's session id and the
// client opens a new session, as after a relay restart; but nothing tells the client to send that request
// (docs/faq.md, Limitations): it needs a reconnect or a restart.
func serveDisabled(w http.ResponseWriter, r *http.Request, name string) {
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
		return
	default: // GET included: no stream to offer, which the spec answers with 405
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	m := readMsg(w, r)
	if m == nil {
		return
	}
	method := str(m["method"])
	var params, meta msg
	json.Unmarshal(m["params"], &params)
	json.Unmarshal(params["_meta"], &meta)
	info := json.RawMessage(mustJSON(map[string]string{"name": name, "version": version})) // RawMessage: a []byte in a map[string]any would be base64
	if method == "initialize" {
		// A server with no tools is the same in every legacy version: a known one is echoed, anything else gets
		// the version the shared children are pinned to (sharedParams).
		ver := str(params["protocolVersion"])
		if !slices.Contains(legacyVersions, ver) {
			ver = "2025-11-25"
		}
		// The session id is what makes a client re-initialize once the server is enabled again (404 on it).
		w.Header().Set("Mcp-Session-Id", newSessionID())
		writeJSON(w, msg{"jsonrpc": v2, "id": m["id"], "result": mustJSON(map[string]any{"protocolVersion": ver,
			"capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": info})})
		return
	}
	// Same split as post: 2026-07-28 in _meta, or another version there without a session.
	modern := meta[metaVersion] != nil && (str(meta[metaVersion]) == modernVersion || r.Header.Get("Mcp-Session-Id") == "")
	if modern && str(meta[metaVersion]) != modernVersion {
		refuseVersion(w, m, meta)
		return
	}
	if _, hasID := m["id"]; !hasID || method == "" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result json.RawMessage
	switch method {
	case "server/discover":
		result = mustJSON(msg{"resultType": json.RawMessage(`"complete"`), "supportedVersions": mustJSON([]string{modernVersion}),
			"capabilities": json.RawMessage(`{"tools":{}}`), "_meta": mustJSON(msg{"io.modelcontextprotocol/serverInfo": info}),
			"ttlMs": json.RawMessage("0"), "cacheScope": json.RawMessage(`"private"`)})
	case "subscriptions/listen":
		// Acknowledged with nothing honored (a disabled server never changes), then held open until the client leaves.
		// shortcut: being enabled again is not signalled on this stream; the client sees the tools on its next
		// tools/list (ttlMs 0). Send a tools list_changed on reload if a modern client keeps an empty list.
		stream(w, r, nil, "message", mustJSON(msg{"jsonrpc": v2, "method": mustJSON("notifications/subscriptions/acknowledged"),
			"params": mustJSON(msg{"_meta": subMeta(m["id"]), "notifications": json.RawMessage("{}")})}), nil, nil)
		return
	case "ping":
		result = json.RawMessage("{}")
	default:
		if result = emptyLists[method]; result == nil {
			w.Header().Set("Content-Type", "application/json")
			w.Write(errorMsg(m["id"], -32601, "server "+name+" is disabled in ringbearer"))
			return
		}
	}
	resp := msg{"jsonrpc": v2, "id": m["id"], "result": result}
	if modern {
		modernResult(resp, method)
	}
	writeJSON(w, resp)
}
