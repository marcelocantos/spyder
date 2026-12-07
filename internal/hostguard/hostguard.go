// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package hostguard keeps web pages away from the daemon's HTTP listener
// (🎯T286). It wraps the whole mux, so REST, MCP, the dashboard, the browser
// player and the stream relay all get the same two checks:
//
//   - Host must name this machine: an IP literal, localhost (or a
//     *.localhost name), this host's own name (with or without .local), the
//     configured bind host, or a name listed in SPYDER_ALLOWED_HOSTS. DNS
//     rebinding always arrives with the attacker's domain in Host, so it
//     fails here. IP literals are accepted because a rebinding page cannot
//     present one, and LAN devices reach the daemon by the Mac's address.
//   - Origin, when a browser sends one, must be the daemon's own origin
//     (same host and port as Host). A page on another site that posts to
//     http://127.0.0.1:3030/... carries its own Origin and is refused.
//     Clients that send no Origin (the CLI, MCP clients, native players,
//     ge servers) are unaffected.
package hostguard

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// AllowedHostsEnv lists extra Host names to accept, comma-separated (for
// example a Tailscale name that ge servers use to reach the daemon).
const AllowedHostsEnv = "SPYDER_ALLOWED_HOSTS"

// Config says which names besides the built-in ones the guard accepts.
type Config struct {
	// BindAddr is the daemon's listen address (":3030", "127.0.0.1:3030",
	// "lab.example:3030"). A named bind host is accepted in Host.
	BindAddr string
	// Hostname is this machine's name; empty means os.Hostname().
	Hostname string
	// Extra are further names to accept (from AllowedHostsEnv).
	Extra []string
}

// ConfigFromEnv builds a Config for bindAddr with the machine's hostname
// and AllowedHostsEnv.
func ConfigFromEnv(bindAddr string) Config {
	cfg := Config{BindAddr: bindAddr}
	if v := os.Getenv(AllowedHostsEnv); v != "" {
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				cfg.Extra = append(cfg.Extra, name)
			}
		}
	}
	return cfg
}

// Guard is the Host/Origin check.
type Guard struct {
	names map[string]bool // lower-case host names accepted besides IPs and localhost
}

// New returns a Guard for cfg.
func New(cfg Config) *Guard {
	g := &Guard{names: map[string]bool{}}
	add := func(name string) {
		name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
		if name != "" {
			g.names[name] = true
		}
	}
	hostname := cfg.Hostname
	if hostname == "" {
		hostname, _ = os.Hostname() // no name → only IPs and localhost
	}
	if hostname != "" {
		add(hostname)
		short, _, _ := strings.Cut(hostname, ".")
		add(short)
		add(short + ".local")
	}
	if host, _, err := net.SplitHostPort(cfg.BindAddr); err == nil {
		add(host)
	}
	for _, name := range cfg.Extra {
		add(name)
	}
	return g
}

// Wrap returns next behind the guard.
func (g *Guard) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.HostAllowed(r.Host) {
			http.Error(w, "spyder: refused request for host "+quote(r.Host)+
				": not a name of this machine (DNS rebinding guard; add it to "+AllowedHostsEnv+" if it is one)",
				http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, r.Host) {
			http.Error(w, "spyder: refused cross-origin request from "+quote(origin),
				http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// HostAllowed reports whether a Host header value names this machine.
func (g *Guard) HostAllowed(hostport string) bool {
	if hostport == "" {
		// Only an HTTP/1.0 client can omit Host (Go refuses HTTP/1.1
		// without it), and no browser does, so DNS rebinding cannot.
		return true
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	return g.names[host]
}

// sameOrigin reports whether origin is http(s)://<host> for the request's
// Host (port included). "null" and other opaque origins never match.
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, host)
}

func quote(s string) string {
	const maxShown = 200
	if len(s) > maxShown {
		s = s[:maxShown] + "…"
	}
	return "\"" + strings.ReplaceAll(s, "\"", "'") + "\""
}
