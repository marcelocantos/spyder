// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package dashboard serves spyder's single-page control UI (🎯T91.5 /
// 🎯T137 / 🎯T138 / 🎯T139): a browser view over the app-channel surface
// (info/tweaks/logs/state/screenshot), a fleet Battery tab, an Idle halt tab
// for running emulators and simulators (🎯T308), and a Verify
// tab for DAG workflows. Mutations go through the same REST tool surface
// (POST /api/v1/<tool>) an agent uses. Verify live state is pushed on
// GET /ws/verify as Snapshot JSON; the tab does not poll.
package dashboard

import (
	_ "embed"
	"net"
	"net/http"
)

// Path is the URL prefix the dashboard is served under.
const Path = "/dashboard"

//go:embed index.html
var indexHTML []byte

//go:embed app.js
var appJS []byte

//go:embed move.js
var moveJS []byte

// moveScriptPath is where the script of movePage is served.
const moveScriptPath = Path + "/move.js"

// movePage is what a loopback IP address answers with when the dashboard
// lives at localhost. A page, not a redirect: a redirect would carry the
// whole fragment across, and could not clear what this origin stored.
const movePage = `<!DOCTYPE html><html lang="en"><meta charset="utf-8"><title>spyder dashboard</title>` +
	`<body>The dashboard is at <a id="there" href="/dashboard">localhost</a>.<script src="` + moveScriptPath + `"></script></body></html>`

// AtLocalhost serves next, except that a page asked for at a loopback IP
// address moves to http://localhost while port returns a port: a passkey
// can belong to localhost but not to an IP address.
func AtLocalhost(port func() string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, got, err := net.SplitHostPort(r.Host)
		if err != nil || (host != "127.0.0.1" && host != "::1") || got != port() ||
			r.Method != http.MethodGet || r.URL.Path == ScriptPath || r.URL.Path == moveScriptPath {
			next.ServeHTTP(w, r)
			return
		}
		securityHeaders(w.Header())
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(movePage))
	})
}

func securityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", ContentSecurityPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}

// ScriptPath is where the page's script is served. The page has no inline
// script, so its Content-Security-Policy can refuse all of it that does not
// come from here.
const ScriptPath = Path + "/app.js"

// ContentSecurityPolicy is sent with every dashboard response. The page
// shows text that apps, devices and verify runs wrote, and holds an owner's
// session, so script may come only from the daemon's own file (no inline
// script, no eval), nothing may frame the page, and the page may talk only
// to the daemon it came from.
const ContentSecurityPolicy = "default-src 'none'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; " +
	"connect-src 'self'; " +
	"base-uri 'none'; " +
	"form-action 'none'; " +
	"frame-ancestors 'none'"

// NewHandler returns an http.Handler serving the dashboard SPA. It handles
// the Path prefix; ScriptPath returns the page's script and any other
// sub-path returns the same single page (the app is client-routed). The page talks to REST and, for Verify, GET /ws/verify
// on the same origin.
func NewHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		securityHeaders(h)
		h.Set("Cache-Control", "no-cache")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if script := map[string][]byte{ScriptPath: appJS, moveScriptPath: moveJS}[r.URL.Path]; script != nil {
			h.Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(script)
			return
		}
		h.Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	})
}
