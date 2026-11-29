package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// guardedRelay serves the fake child behind g; its def carries secrets that must never leak.
func guardedRelay(t *testing.T, g *guard) string {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := newServer("fake", serverDef{Command: exe, Args: []string{"--key=argsecret"}, Env: map[string]string{"RELAY_FAKE_CHILD": "1", "K": "envsecret"}}, io.Discard)
	go s.supervise()
	reg := &registry{servers: map[string]*server{"fake": s}, logDir: t.TempDir(), started: time.Now()}
	ts := httptest.NewServer(newMux(reg, g))
	t.Cleanup(func() { ts.Close(); s.stop() })
	return ts.URL
}

type call struct {
	method, path, body string
	hdr                map[string]string
	host               string
}

func do(t *testing.T, base string, c call) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(c.method, base+c.path, strings.NewReader(c.body))
	if c.body != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	for k, v := range c.hdr {
		req.Header.Set(k, v)
	}
	if c.host != "" {
		req.Host = c.host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

var (
	mcpInit     = call{method: "POST", path: "/servers/fake/mcp", body: initBody}
	adminStatus = call{method: "GET", path: "/admin/status"}
	adminLogs   = call{method: "GET", path: "/admin/logs/relay"}
	adminReload = call{method: "POST", path: "/admin/reload"}
	page        = call{method: "GET", path: "/"}
)

func with(c call, kv ...string) call {
	h := map[string]string{}
	for k, v := range c.hdr {
		h[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		h[kv[i]] = kv[i+1]
	}
	c.hdr = h
	return c
}

func expect(t *testing.T, base string, c call, want int) string {
	t.Helper()
	resp, body := do(t, base, c)
	if resp.StatusCode != want {
		t.Errorf("%s %s host=%q hdr=%v: %d, want %d (%s)", c.method, c.path, c.host, c.hdr, resp.StatusCode, want, body)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%s %s: no nosniff", c.method, c.path)
	}
	if resp.Header.Get(versionHeader) != version {
		t.Errorf("%s %s: %s %q", c.method, c.path, versionHeader, resp.Header.Get(versionHeader))
	}
	return body
}

func TestGuardHostOrigin(t *testing.T) {
	base := guardedRelay(t, newGuard("192.168.1.5:8802", []string{"Relay.Example:443"}, ""))
	for _, c := range []call{mcpInit, adminStatus, adminLogs} {
		bad := c
		bad.host = "evil.example:8802"
		expect(t, base, bad, http.StatusForbidden)
		expect(t, base, with(c, "Origin", "https://evil.example"), http.StatusForbidden)
		expect(t, base, with(c, "Origin", "null"), http.StatusForbidden)
	}
	for _, h := range []string{"localhost:9", "127.0.0.1:8802", "[::1]:1", "192.168.1.5:8802", "relay.example", "LOCALHOST"} {
		c := adminStatus
		c.host = h
		expect(t, base, c, http.StatusOK)
	}
	expect(t, base, with(adminStatus, "Origin", "http://localhost:8802"), http.StatusOK)
	expect(t, base, with(adminStatus, "Origin", "https://relay.example"), http.StatusOK)
	expect(t, base, mcpInit, http.StatusOK)

	// A wildcard -addr adds nothing: "0.0.0.0" is not a name a browser should reach us by.
	if newGuard("0.0.0.0:8802", nil, "").hosts["0.0.0.0"] || newGuard(":8802", nil, "").hosts[""] {
		t.Error("wildcard address accepted as Host")
	}
}

func TestGuardToken(t *testing.T) {
	base := guardedRelay(t, newGuard(defaultAddr, nil, "t0ken"))
	for _, c := range []call{mcpInit, adminStatus, adminLogs, with(adminReload, "X-Ringbearer", "1")} {
		expect(t, base, c, http.StatusUnauthorized)
		expect(t, base, with(c, "Authorization", "Bearer wrong"), http.StatusUnauthorized)
		expect(t, base, with(c, "Authorization", "t0ken"), http.StatusUnauthorized)
		q := c
		q.path += "?token=t0ken"
		expect(t, base, q, http.StatusUnauthorized)
	}
	ok := func(c call) call { return with(c, "Authorization", "Bearer t0ken") }
	expect(t, base, ok(mcpInit), http.StatusOK)
	expect(t, base, ok(adminStatus), http.StatusOK)
	expect(t, base, ok(adminLogs), http.StatusOK)
	// Past the guard: the test registry has no config file, so reload itself answers 400.
	expect(t, base, ok(with(adminReload, "X-Ringbearer", "1")), http.StatusBadRequest)

	// install/status probes send no token: a relay that requires one still counts as running.
	if o := (options{addr: strings.TrimPrefix(base, "http://")}); probe(o) != http.StatusUnauthorized || !answers(o) {
		t.Errorf("probe: %d", probe(o))
	}
	// connect infers a token only from a 401 that ringbearer sent, not from another program on the port.
	if c, v := probeVersion(options{addr: strings.TrimPrefix(base, "http://")}); c != http.StatusUnauthorized || v != version {
		t.Errorf("probeVersion: %d %q", c, v)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer other.Close()
	if c, v := probeVersion(options{addr: strings.TrimPrefix(other.URL, "http://")}); c != http.StatusUnauthorized || v != "" {
		t.Errorf("probeVersion of another program: %d %q", c, v)
	}
}

func TestGuardPageAndCSRF(t *testing.T) {
	base := guardedRelay(t, newGuard(defaultAddr, nil, "t0ken"))
	resp, _ := do(t, base, page)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
		resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("GET /: %d %v", resp.StatusCode, resp.Header)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("CORS header sent")
	}
	// The page is the only exemption: anything below it needs the token.
	expect(t, base, call{method: "GET", path: "/servers/fake/mcp"}, http.StatusUnauthorized)

	// Admin POST without X-Ringbearer: refused even with the token.
	tok := func(c call) call { return with(c, "Authorization", "Bearer t0ken") }
	expect(t, base, tok(adminReload), http.StatusForbidden)
	expect(t, base, tok(call{method: "POST", path: "/admin/servers/fake/stop"}), http.StatusForbidden)
	expect(t, base, tok(with(call{method: "POST", path: "/admin/servers/fake/stop"}, "X-Ringbearer", "1")), http.StatusOK)

	// Status shows neither args nor env, which may hold secrets.
	body := expect(t, base, tok(adminStatus), http.StatusOK)
	if strings.Contains(body, "argsecret") || strings.Contains(body, "envsecret") || strings.Contains(body, `"args"`) || strings.Contains(body, "t0ken") {
		t.Errorf("status leaks the server definition: %s", body)
	}
}

func TestGuardBodyLimit(t *testing.T) {
	base := guardedRelay(t, newGuard(defaultAddr, nil, ""))
	// An initialize that would succeed but for its size.
	body := strings.Replace(initBody, `"params":{`, `"params":{"pad":"`+strings.Repeat("x", maxBody)+`",`, 1)
	resp, err := http.Post(base+"/servers/fake/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("connection cut instead of a 413: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("body over %d bytes: %d", maxBody, resp.StatusCode)
	}
}

func TestGuardNoTokenMode(t *testing.T) {
	base := guardedRelay(t, newGuard(defaultAddr, nil, ""))
	// Without a token, X-Ringbearer still stops cross-site form posts to the admin API.
	expect(t, base, adminReload, http.StatusForbidden)
	expect(t, base, call{method: "POST", path: "/admin/servers/fake/stop"}, http.StatusForbidden)
	// MCP POST: JSON only (forces a CORS preflight on cross-origin pages); media type parameters are fine.
	for ct, want := range map[string]int{"text/plain": 415, "": 415, "application/x-www-form-urlencoded": 415, "Application/JSON; charset=utf-8": 200} {
		resp, err := http.Post(base+"/servers/fake/mcp", ct, strings.NewReader(initBody))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Content-Type %q: %d, want %d", ct, resp.StatusCode, want)
		}
	}
}

func TestBearerScheme(t *testing.T) {
	base := guardedRelay(t, newGuard(defaultAddr, nil, "t0ken"))
	for _, h := range []string{"bearer t0ken", "BEARER t0ken"} {
		expect(t, base, with(adminStatus, "Authorization", h), http.StatusOK)
	}
	expect(t, base, with(adminStatus, "Authorization", "Basic t0ken"), http.StatusUnauthorized)
}

func TestCheckListen(t *testing.T) {
	o := func(addr, cert, key string, hosts ...string) options {
		return options{addr: addr, tlsCert: cert, tlsKey: key, allowHosts: hosts}
	}
	for _, c := range []struct {
		o        options
		hasToken bool
		bad      bool
	}{
		{o("127.0.0.1:8802", "", ""), false, false},
		{o("localhost:8802", "", ""), false, false},
		{o("[::1]:8802", "", ""), false, false},
		{o("0.0.0.0:8802", "", ""), false, true},
		{o("[::]:8802", "", ""), false, true},
		{o(":8802", "", ""), false, true},
		{o("192.168.1.5:8802", "", ""), false, true},
		{o("0.0.0.0:8802", "", ""), true, false},
		{o("127.0.0.1:8802", "", "", "relay.example"), false, true},
		{o("127.0.0.1:8802", "", "", "relay.example"), true, false},
		{o("127.0.0.1:8802", "/c.pem", ""), true, true},
		{o("127.0.0.1:8802", "", "/k.pem"), false, true},
		{o("127.0.0.1:8802", "/c.pem", "/k.pem"), false, false},
		{o("nonsense", "", ""), true, true},
	} {
		err := checkListen(c.o, c.hasToken)
		if (err != nil) != c.bad {
			t.Errorf("%+v token=%v: %v", c.o, c.hasToken, err)
		}
		if err != nil && !c.hasToken && c.o.tlsCert == c.o.tlsKey && !strings.Contains(err.Error(), "-token-file") {
			t.Errorf("message must point to -token-file: %v", err)
		}
	}
	if !exposed(o("127.0.0.1:1", "", "", "relay.example")) || !exposed(o("0.0.0.0:1", "", "")) || exposed(o("127.0.0.1:1", "", "")) {
		t.Error("exposed")
	}
}

func TestLoadToken(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "tok")
	os.WriteFile(f, []byte("  s3cr3t\r\n"), 0o600)
	if tok, err := loadToken(options{tokenFile: f}); err != nil || tok != "s3cr3t" {
		t.Errorf("token file: %q %v", tok, err)
	}
	os.WriteFile(f, []byte(" \n"), 0o600)
	if _, err := loadToken(options{tokenFile: f}); err == nil {
		t.Error("empty token file accepted")
	}
	if _, err := loadToken(options{tokenFile: filepath.Join(dir, "none")}); err == nil {
		t.Error("missing token file accepted")
	}
	if runtime.GOOS != "windows" {
		os.WriteFile(f, []byte("s3cr3t"), 0o600)
		os.Chmod(f, 0o644)
		if _, err := loadToken(options{tokenFile: f}); err == nil {
			t.Error("group/world-readable token file accepted")
		}
	}
	t.Setenv("RB_TEST_TOK", "e")
	t.Setenv(defaultTokenEnv, "d")
	if tok, _ := loadToken(options{tokenEnv: "RB_TEST_TOK"}); tok != "e" {
		t.Errorf("-token-env: %q", tok)
	}
	if tok, _ := loadToken(options{}); tok != "d" {
		t.Errorf("default variable: %q", tok)
	}
}

func TestBaseURL(t *testing.T) {
	for addr, want := range map[string]string{"0.0.0.0:1": "http://127.0.0.1:1", ":1": "http://127.0.0.1:1", "[::]:1": "http://127.0.0.1:1", "10.0.0.2:1": "http://10.0.0.2:1"} {
		if got := baseURL(options{addr: addr}); got != want {
			t.Errorf("%s: %s, want %s", addr, got, want)
		}
	}
	if got := baseURL(options{addr: "[::1]:1", tlsCert: "c"}); got != "https://[::1]:1" {
		t.Errorf("tls: %s", got)
	}
}
