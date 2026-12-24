// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package rest exposes spyder's tool surface as a plain HTTP+JSON
// API on the same listener as the MCP streamable transport. The REST
// handlers share the same Handler.Dispatch path as MCP, so reservation
// state is transport-agnostic: an agent holding a reservation via MCP
// blocks a shell script hitting REST and vice versa.
//
// Shape:
//
//	POST /api/v1/<tool>
//	  request body:  JSON object of the tool's arguments (same as MCP)
//	  response body: JSON marshalling of mcp.CallToolResult
//	                 ({"content":[{"type":"text","text":"…"}, …],
//	                   "isError": bool})
//
// Image-bearing tools (screenshot with inline=true) yield an image
// content block with base64 data + mimeType, identical to the MCP
// surface; by default the screenshot tools return a saved-file path
// JSON instead (🎯T114).
package rest

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/localauth"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/requester"
)

// Prefix is the URL prefix under which REST endpoints live.
const Prefix = "/api/v1/"

// StreamPath is the URL path for the SSE live log stream endpoint.
const StreamPath = Prefix + "log_stream"

// HealthPath is the URL path for the live health-model snapshot (🎯T90.3).
// Unlike the tool endpoints it is GET-only: health is a pull-only query of
// the daemon's in-process model, never a mutation.
const HealthPath = Prefix + "health"

// NewHandler returns an http.Handler that routes Prefix/<tool>
// POST requests to h.Dispatch. Unknown tools return 404; non-POST
// methods return 405; malformed JSON bodies return 400. The special
// path /api/v1/log_stream is handled by the SSE streaming handler.
func NewHandler(h *spydermcp.Handler) http.Handler {
	return NewHandlerWithCommentary(h, nil)
}

// NewHandlerWithCommentary is NewHandler plus the commentary stream and its
// calls back to an app (commentary.go), over the app channel manager, which
// may be nil.
func NewHandlerWithCommentary(h *spydermcp.Handler, apps *appchannel.Manager) http.Handler {
	ch := &commentaryHandler{session: managerSessions(apps)}
	if apps != nil {
		ch.stream = apps.Commentary()
	}
	return &restHandler{
		h:          h,
		stream:     NewStreamHandler(h),
		commentary: ch,
	}
}

type restHandler struct {
	h          *spydermcp.Handler
	stream     http.Handler
	commentary *commentaryHandler
}

func (rh *restHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		slog.Info("rest",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"duration_ms", time.Since(started).Milliseconds(),
			"remote", r.RemoteAddr)
	}()
	rh.serve(sw, r)
}

// statusWriter captures the HTTP status code so the access log can record it.
type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

// Unwrap lets http.ResponseController flush individual SSE events
// through the access logger even when a device produces very few lines.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusWriter) WriteHeader(code int) {
	if !s.wrote {
		s.status = code
		s.wrote = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(b)
}

func (rh *restHandler) serve(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, Prefix) {
		http.NotFound(w, r)
		return
	}
	// The SSE log_stream endpoint has its own handler.
	if r.URL.Path == StreamPath {
		rh.stream.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == CommentaryPath {
		rh.commentary.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == CommentaryHeardPath || r.URL.Path == CommentaryScreenshotPath {
		rh.commentary.serveCall(w, r)
		return
	}
	// Health is a GET-only pull of the daemon's in-process model (🎯T90.3),
	// the single source of truth shared by the health() app_exec builtin and
	// `spyder status`. Handled before the POST-dispatch path below.
	if r.URL.Path == HealthPath {
		rh.serveHealth(w, r)
		return
	}
	tool := strings.TrimPrefix(r.URL.Path, Prefix)
	if tool == "" || strings.Contains(tool, "/") {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Empty body is valid for tools with no arguments (e.g. reservations).
	args := map[string]any{}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "reading body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &args); err != nil {
			http.Error(w, "parsing JSON body: "+err.Error(), http.StatusBadRequest)
			return
		}
	}

	// A verb the owner gate refuses answers 403 in the same shape as the
	// routes that are not verbs. The status is what a browser can trust: an
	// app's own error text rides inside a 200, never in a status.
	if msg := spydermcp.OwnerRefusal(r.Context(), tool, args); msg != "" {
		writeOwnerRefusal(w, msg)
		return
	}

	result, err := rh.h.Dispatch(requester.WithRequest(r.Context(), r), tool, args)
	if err != nil {
		code := http.StatusBadRequest
		if strings.HasPrefix(err.Error(), "unknown tool") {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// serveHealth writes the unified health report as JSON (🎯T99.5 / T99.6):
// model entities + doctor/wedge shared finding + in-flight tool calls.
// Same bytes `spyder status` and health() consume.
func (rh *restHandler) serveHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rep := rh.h.HealthReport()
	// Anyone who can reach the port may ask whether the daemon is well;
	// the details (sudo grant paths, calls in flight) are the owner's.
	if !localauth.Trusted(r.Context()) && !spydermcp.OwnerGateOff() {
		rep = rep.Redacted()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rep)
}

// RefuseUnlessOwner answers 403 with the owner gate's refusal, and returns
// true, when a REST route that is not a verb (name in the gate's table)
// is called without the local credential. The body has the shape the CLI
// reads daemon errors in.
func RefuseUnlessOwner(w http.ResponseWriter, r *http.Request, name string) bool {
	msg := spydermcp.OwnerRefusal(r.Context(), name, nil)
	if msg == "" {
		return false
	}
	writeOwnerRefusal(w, msg)
	return true
}

func writeOwnerRefusal(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "owner_credential_required", "message": msg})
}

// OwnerOnly serves next only to a caller with the local credential.
func OwnerOnly(name string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if RefuseUnlessOwner(w, r, name) {
			return
		}
		next(w, r)
	}
}
