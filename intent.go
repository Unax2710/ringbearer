package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The relay asks the model why it calls each tool: tools/list gets an optional "intent" argument on every tool, a
// tools/call has it removed before the server sees it, and the calls history keeps its first 200 characters. Per server,
// "intent": "off" turns it off and "intentExclude" leaves some tools out. A tool whose schema already has an intent
// argument keeps its own: nothing is added, nothing removed.

const intentDescription = "Why you call this tool (the user's goal), e.g. 'check VAT of invoice 3640'."

var intentProperty = mustJSON(map[string]string{"type": "string", "description": intentDescription})

// intentOn: tool gets the intent argument on this server.
func (d serverDef) intentOn(tool string) bool {
	return d.Intent != "off" && !slices.Contains(d.IntentExclude, tool)
}

// withIntent adds the intent argument, last in inputSchema.properties, to the tools of a tools/list result. The other
// properties keep their order and bytes. It also notes which tools have an intent argument of their own. A result it
// cannot read is returned as is.
func (s *server) withIntent(result json.RawMessage) json.RawMessage {
	var r msg
	var tools []msg
	if json.Unmarshal(result, &r) != nil || json.Unmarshal(r["tools"], &tools) != nil {
		return result
	}
	s.mu.Lock() // not held while decoding: every request of the server takes it
	def := s.def
	s.mu.Unlock()
	owns := map[string]bool{}
	changed := false
	for _, t := range tools {
		name := str(t["name"])
		var schema, props msg
		if json.Unmarshal(t["inputSchema"], &schema) != nil || schema == nil {
			continue // no schema: nothing to add the argument to
		}
		raw := bytes.TrimSpace(schema["properties"])
		if len(raw) > 0 && (json.Unmarshal(raw, &props) != nil || props == nil) {
			continue // not an object
		}
		_, own := props["intent"]
		owns[name] = own
		if own || !def.intentOn(name) {
			continue
		}
		if len(props) == 0 {
			raw = []byte(`{"intent":` + string(intentProperty) + `}`)
		} else { // appended to the raw object: re-encoding a map would sort the properties
			raw = []byte(string(raw[:len(raw)-1]) + `,"intent":` + string(intentProperty) + "}")
		}
		schema["properties"] = raw
		t["inputSchema"] = mustJSON(schema)
		changed = true
	}
	s.mu.Lock()
	if s.ownIntent == nil {
		s.ownIntent = map[string]bool{}
	}
	maps.Copy(s.ownIntent, owns)
	s.mu.Unlock()
	if !changed {
		return result
	}
	r["tools"] = mustJSON(tools)
	return mustJSON(r)
}

// intentsOf counts the intents of k's calls in w for client ("" for all), the maxErrors most frequent, replays left out.
// Read from the day files when the tool detail asks, as errorsOf does: intents are mostly unique, the stats cache would
// hold one per call.
func intentsOf(dir string, w statWindow, client string, k toolKey) []errorCount {
	first := time.Unix(0, w.from).Format(time.DateOnly)
	counts := map[string]int{}
	for _, name := range dayFiles(dir) {
		// A call is written when it ends: the period's are in its first day's file and after, up to w.last for a range.
		if day, _ := dayFile(name); day < first || w.last != "" && day > w.last {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name)) // whole, then closed: Windows cannot delete an open file
		if err != nil {
			continue
		}
		for b := range bytes.Lines(data) {
			if !bytes.Contains(b, []byte(`"intent":`)) {
				continue // most lines have none: not decoded
			}
			var c callRecord
			if json.Unmarshal(b, &c) != nil || c.Seq <= 0 || c.Intent == "" || c.Status == "replayed" || !w.in(c.Time.UnixNano()) ||
				c.Server != k.server || c.Method != k.method || c.Name != k.name || client != "" && c.Client != client {
				continue
			}
			counts[c.Intent]++
		}
	}
	return topTexts(counts)
}

// takeIntent removes the intent argument from a tools/call's arguments and returns it as text, 200 characters at most: a
// value that is not a string is kept as its JSON, so a client that sends one never fails. "" when there is none, or when
// intent is off for the tool. Off, it is still removed from a tool whose listed schema has none: a client may hold a
// list from before the switch, and a strict server would refuse the unknown argument.
// shortcut: a tool is known to own an intent argument only once its list went through the relay since it started; until
// then a call's intent is removed (on) or left (off). Fetch the list at the child's start if a real server owns one.
func (s *server) takeIntent(m msg) string {
	var p msg
	var args map[string]json.RawMessage
	if json.Unmarshal(m["params"], &p) != nil || json.Unmarshal(p["arguments"], &args) != nil {
		return ""
	}
	raw, ok := args["intent"]
	if !ok {
		return ""
	}
	name := str(p["name"])
	s.mu.Lock()
	on := s.def.intentOn(name)
	own, listed := s.ownIntent[name]
	s.mu.Unlock()
	if own || !on && !listed {
		return ""
	}
	delete(args, "intent")
	p["arguments"] = mustJSON(args)
	m["params"] = mustJSON(p)
	if !on {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	return errorText(strings.TrimSpace(text))
}
