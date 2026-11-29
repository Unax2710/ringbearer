package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func lastSeq() int64 {
	activity.mu.Lock()
	defer activity.mu.Unlock()
	return activity.seq
}

func TestActivityRing(t *testing.T) {
	var a activityLog
	for range 600 {
		a.add(callRecord{Method: "x"})
	}
	if got, seq := a.since(0); len(got) != ringSize || got[0].Seq != 101 || got[len(got)-1].Seq != 600 || seq != 600 {
		t.Fatalf("since(0): %d calls, %d..%d, seq %d", len(got), got[0].Seq, got[len(got)-1].Seq, seq)
	}
	if got, _ := a.since(598); len(got) != 2 || got[0].Seq != 599 {
		t.Fatalf("since(598): %v", got)
	}
	// A dashboard still polling with the seq of a relay that has since restarted gets everything again.
	if got, _ := a.since(9999); len(got) != ringSize {
		t.Fatalf("since(future): %d calls", len(got))
	}
}

func TestActivity(t *testing.T) {
	s, base := newTestServer(t)
	seq0 := lastSeq()
	_, sess := post(t, base, "", strings.Replace(initBody, `"name":"test"`, `"name":"actA"`, 1))
	post(t, base, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sleep","arguments":{"seconds":0,"secret":"hunter2"}}}`)
	post(t, base, sess, `{"jsonrpc":"2.0","id":2,"method":"nope"}`)
	post(t, base, sess, `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"https://u:pw@h.example/x?token=s#f"}}`)
	post(t, base, sess, `{"jsonrpc":"2.0","id":4,"method":"ping"}`) // answered by the relay: not an activity entry
	// 2026-07-28: the client is in _meta.
	send(t, newModernPost(context.Background(), base, modernBody("5", "tools/list", "")))
	// No clientInfo: the User-Agent names the client.
	req := newPost(context.Background(), base, `{"jsonrpc":"2.0","id":6,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{}}}`)
	req.Header.Set("User-Agent", "probe/2.5 (test)")
	send(t, req)

	resp, err := http.Get(base + "/admin/calls?since=" + strconv.FormatInt(seq0, 10))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "pw") || strings.Contains(string(raw), "token") {
		t.Fatalf("arguments or URI secrets in the activity log: %s", raw)
	}
	var out struct {
		Seq   int64
		Calls []callRecord
	}
	json.Unmarshal(raw, &out)
	var got []string
	for _, c := range out.Calls {
		got = append(got, strings.Join([]string{c.Client, c.Version, c.Server, c.Method, c.Name, c.Status, strconv.Itoa(c.Code)}, "|"))
	}
	want := []string{
		"actA|1|fake|initialize||ok|0",
		"actA|1|fake|tools/call|sleep|ok|0",
		"actA|1|fake|nope||error|-32601",
		"actA|1|fake|resources/read|https://h.example/x|error|-32601",
		"modern|1|fake|tools/list||ok|0",
		"probe|2.5|fake|initialize||ok|0",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || out.Seq != seq0+int64(len(want)) {
		t.Fatalf("activity (seq %d):\n%s\nwant:\n%s", out.Seq, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if c := s.status().Clients["actA"]; c.Calls != 4 || c.Errors != 2 {
		t.Fatalf("per-client counters: %+v", s.status().Clients)
	}
}

// sseEvents reads an SSE stream into a channel of "event data" pairs.
func sseEvents(body io.Reader) chan [2]string {
	ch := make(chan [2]string, 16)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(body)
		var ev, data string
		for sc.Scan() {
			switch l := sc.Text(); {
			case strings.HasPrefix(l, "event: "):
				ev = l[7:]
			case strings.HasPrefix(l, "data: "):
				data = l[6:]
			case l == "" && data != "":
				ch <- [2]string{ev, data}
				ev, data = "", ""
			}
		}
	}()
	return ch
}

func next(t *testing.T, ch chan [2]string) [2]string {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(10 * time.Second):
		t.Fatal("no SSE event within 10 s")
		return [2]string{}
	}
}

func TestLegacySSE(t *testing.T) {
	base := newTestRelay(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/servers/fake/sse", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	events := sseEvents(resp.Body)
	e := next(t, events)
	if e[0] != "endpoint" || !strings.HasPrefix(e[1], "/servers/fake/sse?sessionId=") {
		t.Fatalf("first event: %v", e)
	}
	u, _ := url.Parse(base + "/servers/fake/sse")
	endpoint := u.ResolveReference(&url.URL{Path: "/servers/fake/sse", RawQuery: strings.SplitN(e[1], "?", 2)[1]}).String()
	postTo := func(target, body string) int {
		t.Helper()
		r, _ := http.NewRequest("POST", target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	expect := func(body, want string) {
		t.Helper()
		if code := postTo(endpoint, body); code != http.StatusAccepted {
			t.Fatalf("POST %s: HTTP %d", body, code)
		}
		if e := next(t, events); e[0] != "message" || !strings.Contains(e[1], want) {
			t.Fatalf("after %s: %v, want %s", body, e, want)
		}
	}
	expect(initBody, `"serverInfo"`)
	postTo(endpoint, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	expect(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, `"sleep"`)
	expect(`{"jsonrpc":"2.0","id":2,"method":"ping"}`, `"result":{}`)
	expect(`{"jsonrpc":"2.0","id":3,"method":"echo","params":{"_meta":{"progressToken":"p"},"value":"v"}}`, `"progressToken":"p"`)
	if e := next(t, events); !strings.Contains(e[1], `"id":3`) || !strings.Contains(e[1], `"v"`) {
		t.Fatalf("echo reply: %v", e)
	}
	if code := postTo(base+"/servers/fake/sse?sessionId=nope", `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`); code != http.StatusNotFound {
		t.Fatalf("unknown session: HTTP %d", code)
	}
	cancel() // the stream closes: its session goes
	for i := 0; postTo(endpoint, `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`) != http.StatusNotFound; i++ {
		if i == 50 {
			t.Fatal("session still alive after its stream closed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
