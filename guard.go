package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const (
	defaultTokenEnv = "RINGBEARER_TOKEN"
	maxBody         = 16 << 20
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
		if !g.hosts[hostname(r.Host)] {
			http.Error(w, "host refused", http.StatusForbidden)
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
			tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			sum := sha256.Sum256([]byte(tok)) // hashing makes the compare constant-time whatever the length
			if !ok || subtle.ConstantTimeCompare(sum[:], g.token[:]) != 1 {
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

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// checkListen refuses settings that would expose the relay: hasToken tells whether the token variable is set.
func checkListen(o options, hasToken bool) error {
	if (o.tlsCert == "") != (o.tlsKey == "") {
		return fmt.Errorf("-tls-cert and -tls-key go together: give both or neither")
	}
	host, _, err := net.SplitHostPort(o.addr)
	if err != nil {
		return fmt.Errorf("-addr %s: %w", o.addr, err)
	}
	if !hasToken && !isLoopback(hostname(host)) {
		return fmt.Errorf("refusing to listen on %s without a token: other machines could reach the MCP servers and the admin API.\n"+
			"Either listen on loopback only (-addr 127.0.0.1:8802), or set the environment variable %s to a long random secret "+
			"(clients then send \"Authorization: Bearer <token>\")", o.addr, o.tokenEnv)
	}
	return nil
}
