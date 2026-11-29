package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
)

const (
	defaultTokenEnv = "RINGBEARER_TOKEN"
	maxBody         = 16 << 20

	// versionHeader marks every response as ringbearer's, so that a 401 from another program on the port is not taken for ours.
	versionHeader = "Ringbearer-Version"
)

// guard protects every route against DNS rebinding (Host), cross-site pages (Origin, X-Ringbearer)
// and, when a token is configured, anyone who doesn't hold it.
type guard struct {
	hosts map[string]bool // allowed host names, for both Host and Origin
	token *[32]byte       // sha256 of the token; nil: no token required
}

func newGuard(addr string, allowHosts []string, token string) *guard {
	g := &guard{hosts: map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}}
	if h := hostname(addr); !isWildcard(h) {
		g.hosts[h] = true
	}
	for _, h := range allowHosts {
		g.hosts[hostname(h)] = true
	}
	if token != "" {
		sum := sha256.Sum256([]byte(token))
		g.token = &sum
	}
	return g
}

func (g *guard) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set(versionHeader, version)
		if !g.hosts[hostname(r.Host)] {
			http.Error(w, "host refused: to accept this name, start ringbearer with -allow-host <name> (and a -token-file)", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || !g.hosts[strings.ToLower(u.Hostname())] {
				http.Error(w, "origin refused", http.StatusForbidden)
				return
			}
		}
		// GET / is the static dashboard, without data: it must load before the page can send the token.
		page := r.URL.Path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead)
		if g.token != nil && !page {
			scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
			sum := sha256.Sum256([]byte(tok)) // hashing makes the compare constant-time whatever the length
			if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(sum[:], g.token[:]) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "token required", http.StatusUnauthorized)
				return
			}
		}
		// A cross-site page can't send a custom header without a CORS preflight, which we never approve.
		if strings.HasPrefix(r.URL.Path, "/admin/") && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Ringbearer") != "1" {
			http.Error(w, "X-Ringbearer: 1 header required", http.StatusForbidden)
			return
		}
		if r.ContentLength > maxBody { // a chunked body over the limit is cut by MaxBytesReader instead (400)
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		h.ServeHTTP(w, r)
	})
}

// hostname returns the lowercase host of "host", "host:port" or "[v6]:port".
func hostname(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		hostport = h
	}
	return strings.ToLower(strings.Trim(hostport, "[]"))
}

func isWildcard(host string) bool {
	ip := net.ParseIP(host)
	return host == "" || (ip != nil && ip.IsUnspecified())
}

// loopbackAddr resolves addr the way Listen does: a name counts by the address it resolves to.
// The relay checks the address it actually got again after Listen.
func loopbackAddr(addr string) bool {
	a, err := net.ResolveTCPAddr("tcp", addr)
	return err == nil && a.IP.IsLoopback()
}

// exposed: the relay is reachable beyond this machine, directly or through a reverse proxy.
func exposed(o options) bool { return len(o.allowHosts) > 0 || !loopbackAddr(o.addr) }

func tokenEnvName(o options) string {
	if o.tokenEnv == "" {
		return defaultTokenEnv
	}
	return o.tokenEnv
}

func noTokenErr(addr string) error {
	return fmt.Errorf("refusing to listen on %s without a token: other machines could reach the MCP servers and the admin API.\n"+
		"Either listen on loopback only (-addr 127.0.0.1:8802), or put a long random secret in a file only you can read "+
		"and pass -token-file <path> (clients then send \"Authorization: Bearer <token>\")", addr)
}

// checkListen refuses settings that would expose the relay without a token.
func checkListen(o options, hasToken bool) error {
	if (o.tlsCert == "") != (o.tlsKey == "") {
		return fmt.Errorf("-tls-cert and -tls-key go together: give both or neither")
	}
	if _, _, err := net.SplitHostPort(o.addr); err != nil {
		return fmt.Errorf("-addr %s: %w", o.addr, err)
	}
	switch {
	case hasToken:
	case len(o.allowHosts) > 0:
		return fmt.Errorf("-allow-host exposes the relay beyond this machine: set -token-file")
	case !loopbackAddr(o.addr):
		return noTokenErr(o.addr)
	}
	return nil
}

// loadToken reads the token from -token-file, else from the -token-env variable ("" = no token).
func loadToken(o options) (string, error) {
	if o.tokenFile == "" {
		return os.Getenv(tokenEnvName(o)), nil
	}
	st, err := os.Stat(o.tokenFile)
	if err != nil {
		return "", err
	}
	// shortcut: on Windows the file is only protected by the ACLs of the folder it is in (fine in the user profile); check its DACL if that is not enough.
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("-token-file %s can be read by other users: chmod 600 it", o.tokenFile)
	}
	raw, err := os.ReadFile(o.tokenFile)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", fmt.Errorf("-token-file %s is empty", o.tokenFile)
	}
	return tok, nil
}
