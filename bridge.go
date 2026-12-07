package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const bridgeUsage = "usage: ringbearer bridge [-addr host:port] [-tls-cert file] [-token-file file | -token-env VAR] <server>"

// bridgeCmd runs `ringbearer bridge [flags] <server>`: Claude Desktop only launches stdio servers, so it
// starts this small process per server, which forwards to the server shared in the relay.
// stdout carries only JSON-RPC; logs go to stderr, which Desktop keeps in its own log.
func bridgeCmd(args []string) int {
	if len(args) == 0 || strings.HasPrefix(args[len(args)-1], "-") {
		fmt.Fprintln(os.Stderr, bridgeUsage)
		return 2
	}
	name := args[len(args)-1]
	_, o, err := parseArgs(args[:len(args)-1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n%s\n", bridgeUsage, err)
		return 2
	}
	log.SetPrefix("ringbearer bridge " + name + ": ")
	b, err := newBridge(o, name)
	if err != nil {
		log.Print(err)
		return 1
	}
	b.run(os.Stdin)
	return 0
}

type bridge struct {
	url, token string
	client     *http.Client
	retryFor   time.Duration   // how long a request waits for an unreachable relay
	ctx        context.Context // ends when stdin closes: stops the GET stream and in-flight requests

	outMu sync.Mutex
	out   io.Writer

	mu        sync.Mutex
	sid       string // "" until initialize (and for 2026-07-28 clients, which have no session)
	proto     string
	init      []byte                        // the client's initialize, replayed when the relay lost the session
	inflight  map[string]context.CancelFunc // by JSON-RPC id
	listening bool                          // the GET stream loop runs
	gone      bool                          // the relay answered 404 to initialize: server removed

	reinitMu sync.Mutex
}

func newBridge(o options, name string) (*bridge, error) {
	token, err := loadToken(o)
	if err != nil {
		return nil, err
	}
	// A wildcard -addr is dialed on loopback (baseURL).
	if token != "" && o.tlsCert == "" && !isWildcard(hostname(o.addr)) && !localAddr(o.addr) {
		return nil, fmt.Errorf("refusing to send the token over plain HTTP to %s, which is not an address of this machine: give the relay's certificate with -tls-cert", o.addr)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// A new connection per request: then only a refused dial proves a request was not sent. On a reused connection
	// that a restarted relay closed, the request fails with EOF, which also happens after the relay read it.
	tr.DisableKeepAlives = true
	if token != "" && o.tlsCert == "" {
		// The check above saw one resolution; each request resolves and dials again (DNS, IPv6, network change).
		tr.Proxy = nil // a proxy would get the token in clear
		tr.DialContext = localOnly(tr.DialContext)
	}
	if o.tlsCert != "" {
		pin, err := leafCert(o.tlsCert)
		if err != nil {
			return nil, err
		}
		// Pinned to the relay's own certificate: works when it is self-signed or issued for another name than the one dialed.
		// shortcut: a renewed certificate needs a Claude Desktop restart (the file is read once); reload it on mismatch if that hurts.
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, pin) {
				return errors.New("the relay's certificate is not the one in -tls-cert")
			}
			return nil
		}}
	}
	return &bridge{
		url:   baseURL(o) + "/servers/" + url.PathEscape(name) + "/mcp",
		token: token,
		// No timeout: a tool call can last minutes, the relay keeps its stream alive.
		// shortcut: a relay that vanishes without closing the TCP connection (remote host down) hangs that request; add an idle read deadline if it shows up.
		client:   &http.Client{Transport: tr},
		retryFor: 30 * time.Second,
		out:      os.Stdout,
		inflight: map[string]context.CancelFunc{},
	}, nil
}

// localAddr reports whether addr resolves to an address of this machine (see localIP).
// Not for listening: a relay on a LAN address is reachable from other machines (see exposed).
func localAddr(addr string) bool {
	a, err := net.ResolveTCPAddr("tcp", addr)
	return err == nil && localIP(a.IP, a.Zone)
}

// localIP reports whether ip is loopback or an address of one of this machine's interfaces (a relay bound on this
// host's LAN address), where the traffic does not leave the host. The interfaces are read on each call: they change.
// A link-local IPv6 address is only ours on its own interface: its zone must name that interface.
func localIP(ip net.IP, zone string) bool {
	if ip.IsLoopback() {
		return true
	}
	ifs, _ := net.Interfaces()
	for _, ifi := range ifs {
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if ok && n.IP.Equal(ip) && onInterface(ip, zone, ifi) {
				return true
			}
		}
	}
	return false
}

// onInterface reports whether ip, an address of ifi, was reached there: an IPv6 link-local address exists on each
// link, so its zone must name ifi. IPv4 link-local (169.254/16) has no zone.
func onInterface(ip net.IP, zone string, ifi net.Interface) bool {
	return ip.To4() != nil || !ip.IsLinkLocalUnicast() || zone == ifi.Name || zone == strconv.Itoa(ifi.Index)
}

// localOnly wraps a dialer so that a connection to an address that is not this machine's is closed before
// anything is written on it: the token goes in clear over plain HTTP.
func localOnly(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if ta, ok := c.RemoteAddr().(*net.TCPAddr); !ok || !localIP(ta.IP, ta.Zone) {
			remote := c.RemoteAddr()
			c.Close()
			return nil, fmt.Errorf("refusing to send the token over plain HTTP to %s (dialed for %s), which is not an address of this machine: give the relay's certificate with -tls-cert", remote, addr)
		}
		return c, nil
	}
}

// leafCert returns the first certificate of a PEM file (the leaf in a full chain).
func leafCert(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for {
		var blk *pem.Block
		if blk, raw = pem.Decode(raw); blk == nil {
			return nil, fmt.Errorf("-tls-cert %s: no certificate found", path)
		}
		if blk.Type == "CERTIFICATE" {
			return blk.Bytes, nil
		}
	}
}

// run forwards stdin (one JSON-RPC message per line) until it closes. Each message is posted in its own
// goroutine, so a long tools/call does not hold back a ping or a cancellation.
func (b *bridge) run(in io.Reader) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	b.ctx = ctx
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			// Answered here, with id null: the client would otherwise wait for a reply forever.
			switch {
			case !json.Valid(line):
				b.write(errorMsg(nil, -32700, "Parse error"))
			case line[0] == '[':
				b.write(errorMsg(nil, -32600, "JSON-RPC batches are not supported"))
			case json.Unmarshal(line, &m) != nil:
				b.write(errorMsg(nil, -32600, "Invalid Request"))
			case m.Method == "initialize":
				b.mu.Lock()
				b.init = line
				b.mu.Unlock()
				b.forward(line, m.ID, true) // synchronous: the session must exist before the next message
			case m.Method == "":
				// a reply to a server request: the relay never forwards any, nothing to answer
			case m.ID == nil:
				if m.Method == "notifications/cancelled" {
					var p struct {
						RequestID json.RawMessage `json:"requestId"`
					}
					json.Unmarshal(m.Params, &p)
					b.cancel(p.RequestID)
				}
				go b.forward(line, nil, false)
			default:
				go b.forward(line, m.ID, false)
			}
		}
		if err != nil {
			break
		}
	}
	// Desktop closed our stdin: free the relay's session, then exit (in-flight replies have nobody to read them).
	stop()
	if sid, _ := b.session(); sid != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, b.url, nil)
		b.headers(req, sid)
		if resp, err := b.client.Do(req); err == nil {
			resp.Body.Close()
		}
	}
}

// cancel aborts the POST of a cancelled request. Without a session (2026-07-28) closing the stream IS the
// cancellation; with one, the relay still routes the notification to the server, and the dropped stream frees both sides.
func (b *bridge) cancel(id json.RawMessage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.inflight[key(id)]; c != nil {
		c()
	}
}

func (b *bridge) session() (sid, proto string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sid, b.proto
}

func (b *bridge) headers(req *http.Request, sid string) {
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
		if _, proto := b.session(); proto != "" {
			req.Header.Set("MCP-Protocol-Version", proto)
		}
	}
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
}

func (b *bridge) post(ctx context.Context, body []byte, sid string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	b.headers(req, sid)
	return b.client.Do(req)
}

var errGone = errors.New("this server is not in the relay's config (removed)")

// roundTrip posts a message. Only when it provably did not reach the server (connection refused, or 404 on a
// session the relay forgot after a restart) is it sent again: after a transparent re-initialize, or with a
// short backoff for up to retryFor. Any other error may come after the relay read the request: never resent.
func (b *bridge) roundTrip(ctx context.Context, body []byte) (*http.Response, error) {
	deadline := time.Now().Add(b.retryFor)
	reinited := false
	for {
		sid, _ := b.session()
		resp, err := b.post(ctx, body, sid)
		var op *net.OpError
		switch {
		case err == nil && resp.StatusCode == http.StatusNotFound && sid != "" && !reinited:
			resp.Body.Close()
			if err = b.reinit(sid); err == nil {
				reinited = true
				continue
			}
			if err == errGone {
				return nil, err
			}
		case err == nil:
			return resp, nil
		case !errors.As(err, &op) || op.Op != "dial":
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// forward sends one client message and writes the relay's reply messages to stdout, in order.
func (b *bridge) forward(body []byte, id json.RawMessage, isInit bool) {
	ctx, cancel := context.WithCancel(b.ctx)
	defer cancel()
	if id != nil {
		b.mu.Lock()
		b.inflight[key(id)] = cancel
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			delete(b.inflight, key(id))
			b.mu.Unlock()
		}()
	}
	resp, err := b.roundTrip(ctx, body)
	switch {
	case err != nil && ctx.Err() != nil:
		return // cancelled by the client, or stdin closed: nobody waits for an answer
	case err == errGone:
		b.fail(id, "ringbearer: "+err.Error())
		return
	case err != nil:
		b.fail(id, fmt.Sprintf("ringbearer relay unreachable at %s: %v", b.url, err))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		// A JSON-RPC answer carried by an error status (e.g. -32022 with the supported versions): passed on as is.
		if id != nil && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") && isReply(text) {
			b.write(text)
			return
		}
		b.fail(id, fmt.Sprintf("ringbearer relay: %s: %s", resp.Status, bytes.TrimSpace(text)))
		return
	}
	answered := false
	messages(resp, func(m []byte) {
		if isInit {
			b.adopt(resp, m)
		}
		answered = answered || isReply(m)
		b.write(m)
	})
	// The request reached the server: it is never sent twice (a tools/call could run twice), its caller gets an error.
	if id != nil && !answered && ctx.Err() == nil {
		b.fail(id, "connection to the ringbearer relay lost before the reply")
	}
}

func isReply(m []byte) bool {
	var v struct {
		Method string `json:"method"`
	}
	return json.Unmarshal(m, &v) == nil && v.Method == ""
}

// adopt keeps the session of a successful initialize reply, and opens the stream of server notifications.
func (b *bridge) adopt(resp *http.Response, m []byte) bool {
	var r struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if json.Unmarshal(m, &r) != nil || r.Result.ProtocolVersion == "" {
		return false
	}
	b.mu.Lock()
	b.sid, b.proto = resp.Header.Get("Mcp-Session-Id"), r.Result.ProtocolVersion
	if b.gone {
		log.Printf("the server is back in the relay's config")
	}
	start := !b.listening
	b.listening, b.gone = true, false
	b.mu.Unlock()
	if start {
		go b.listenLoop()
	}
	return true
}

// reinit replays the client's initialize after a relay restart; its reply is not written (the client
// already has one). Concurrent requests that all hit the 404 share one re-initialize.
func (b *bridge) reinit(old string) error {
	b.reinitMu.Lock()
	defer b.reinitMu.Unlock()
	b.mu.Lock()
	cur, init := b.sid, b.init
	b.mu.Unlock()
	if cur != old {
		return nil
	}
	if init == nil {
		return errors.New("no initialize to replay")
	}
	// Bounded: it holds reinitMu. A restarted relay may have to start the server first (npx can take a while).
	ctx, cancel := context.WithTimeout(b.ctx, time.Minute)
	defer cancel()
	resp, err := b.post(ctx, init, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		b.mu.Lock()
		if !b.gone {
			log.Print(errGone)
		}
		b.gone = true
		b.mu.Unlock()
		return errGone
	}
	ok := false
	messages(resp, func(m []byte) { ok = ok || b.adopt(resp, m) })
	if !ok {
		return fmt.Errorf("re-initialize refused: %s", resp.Status)
	}
	sid, _ := b.session()
	if r, err := b.post(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), sid); err == nil {
		r.Body.Close()
	}
	log.Printf("new relay session (the relay restarted)")
	return nil
}

// listenLoop keeps the GET stream open: notifications that belong to no request (list_changed, logs).
// The relay sends no server requests on it (it answers them itself). It stops while the server is gone
// from the relay's config; the next successful re-initialize starts it again.
// A failing stream is retried after 1 s, then twice as long each time up to 30 s, and logged once when it starts
// failing and once when it works again.
func (b *bridge) listenLoop() {
	wait, failing := time.Second, false
	for b.ctx.Err() == nil {
		sid, _ := b.session()
		req, _ := http.NewRequestWithContext(b.ctx, http.MethodGet, b.url, nil)
		req.Header.Set("Accept", "text/event-stream")
		b.headers(req, sid)
		failure := "" // why this attempt failed
		if resp, err := b.client.Do(req); err != nil {
			failure = err.Error()
		} else {
			gone := false
			switch resp.StatusCode {
			case http.StatusOK:
				// Restored only once the stream delivers something (an event, or the relay's keepalive within 20 s):
				// a 200 that closes at once leaves a failing stream failing, its delay still growing.
				body := resp.Body
				br := bufio.NewReader(body)
				if _, err := br.Peek(1); err == nil {
					if failing {
						log.Printf("notification stream restored")
					}
					wait, failing = time.Second, false
				}
				resp.Body = struct {
					io.Reader
					io.Closer
				}{br, body}
				messages(resp, b.write)
			case http.StatusNotFound:
				// Otherwise the relay restarted while Desktop was idle: the next attempt uses the new session.
				if err := b.reinit(sid); err == errGone {
					gone = true
				} else if err != nil {
					failure = "404, then " + err.Error()
				} else {
					wait = time.Second
				}
			case http.StatusMethodNotAllowed:
				gone = true // no stream offered (a disabled server): the re-initialize after it is enabled starts it again
			default:
				failure = resp.Status
			}
			resp.Body.Close()
			if gone {
				b.mu.Lock()
				b.listening = false
				b.mu.Unlock()
				return
			}
		}
		if b.ctx.Err() != nil {
			return // stdin closed: not a failure
		}
		if failure != "" && !failing {
			log.Printf("notification stream failing (%s): retrying, up to every 30 s", failure)
		}
		failing = failing || failure != ""
		select {
		case <-b.ctx.Done():
		case <-time.After(wait):
		}
		if failing {
			wait = min(2*wait, 30*time.Second)
		}
	}
}

// messages calls fn for each JSON-RPC message of a reply: a JSON body or an SSE stream.
func messages(resp *http.Response, fn func([]byte)) {
	ct := resp.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		if body, err := io.ReadAll(resp.Body); err == nil {
			fn(body)
		}
		return
	}
	if !strings.HasPrefix(ct, "text/event-stream") {
		return
	}
	r := bufio.NewReader(resp.Body)
	var data []byte
	for {
		line, err := r.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(d, []byte(" "))...)
		} else if len(line) == 0 && data != nil {
			fn(data)
			data = nil
		}
		if err != nil {
			return
		}
	}
}

// write puts one message on stdout as a single line; anything that is not JSON is dropped.
func (b *bridge) write(m []byte) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, m); err != nil {
		log.Printf("dropped a reply that is not JSON: %v", err)
		return
	}
	buf.WriteByte('\n')
	b.outMu.Lock()
	defer b.outMu.Unlock()
	b.out.Write(buf.Bytes())
}

func (b *bridge) fail(id json.RawMessage, text string) {
	log.Print(text)
	if id != nil {
		b.write(errorMsg(id, -32000, text))
	}
}
