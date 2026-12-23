// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package rest — the commentary stream: microphone audio that dev builds
// push over the app channel (appchannel/commentary.go), for the service on
// this Mac that turns it into words.
//
// GET /api/v1/commentary_stream?epoch=E&after=N
//
// Response: application/x-ndjson. The first line is {"epoch": E, "after": N}
// (N is 0 when the caller's epoch was not this daemon run's); each later line
// is one appchannel.CommentaryEvent, or {"lost": K} when K events fell out of
// the bounded history before the caller read them. The stream runs until the
// caller disconnects.
//
// It carries what a microphone heard, so only a caller that proves it runs
// as the daemon's owner (localauth) may read it.
//
// POST /api/v1/commentary_heard {session, ready, ttl_ms, reason}
//
// The reader's answer to the app: someone is listening (ready, for ttl_ms),
// or nobody is, and why. The app opens its microphone only while it holds
// such a lease, so every way the path can fail ends in the app showing it is
// not heard. Forwarded to the app as its commentary_heard method; the app's
// commentary status is the response.
//
// GET /api/v1/commentary_screenshot?session=S&max_side=N&quality=Q
//
// A small JPEG of the app's screen (the app downscales and encodes it), for
// a note. Same credential.

package rest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/localauth"
)

// CommentaryPath is the URL path of the commentary stream.
const CommentaryPath = Prefix + "commentary_stream"

// CommentaryHeardPath and CommentaryScreenshotPath are the reader's two
// calls back to an app (commentary_heard, screenshot_app).
const (
	CommentaryHeardPath      = Prefix + "commentary_heard"
	CommentaryScreenshotPath = Prefix + "commentary_screenshot"
)

// commentaryCallTimeout bounds a call to the app: a lease is renewed every
// second or so, and a screenshot is a frame and an encode.
const commentaryCallTimeout = 5 * time.Second

// maxScreenshotSide bounds what a reader may ask for: a note's picture, not
// a full frame.
const maxScreenshotSide = 1280

type commentaryHandler struct {
	stream *appchannel.CommentaryStream
	// session finds a live app session by id; nil when the daemon has no
	// app channel.
	session func(id string) (appSession, bool)
}

// appSession is what the handler needs of an app channel session.
type appSession interface {
	Call(ctx context.Context, method string, params any, timeout time.Duration) (msgpack.RawMessage, error)
}

func managerSessions(m *appchannel.Manager) func(string) (appSession, bool) {
	if m == nil {
		return nil
	}
	return func(id string) (appSession, bool) {
		s, ok := m.GetSession(id)
		if !ok {
			return nil, false
		}
		return s, true
	}
}

// serveCall handles the two calls back to an app.
func (ch *commentaryHandler) serveCall(w http.ResponseWriter, r *http.Request) {
	if !localauth.Trusted(r.Context()) {
		http.Error(w, "commentary calls are for this Mac's owner: send "+localauth.Header, http.StatusForbidden)
		return
	}
	if ch.session == nil {
		http.Error(w, "this daemon has no app channel", http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case CommentaryHeardPath:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Session string `json:"session"`
			Ready   *bool  `json:"ready"`
			TTLMS   int    `json:"ttl_ms"`
			Reason  string `json:"reason"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil || body.Session == "" || body.Ready == nil {
			http.Error(w, "want {session, ready, ttl_ms, reason}", http.StatusBadRequest)
			return
		}
		s, ok := ch.session(body.Session)
		if !ok {
			http.Error(w, "no such session", http.StatusNotFound)
			return
		}
		// The app caps a lease too; spyder passes on no more than it honours.
		ttl := min(max(body.TTLMS, 0), appchannel.MaxLeaseTTLMS)
		params := map[string]any{"ready": *body.Ready, "ttl_ms": ttl, "reason": body.Reason}
		ch.forward(w, r, s, "commentary_heard", params, func(raw msgpack.RawMessage) {
			var out any
			if appchannel.UnpackParams(raw, &out) != nil {
				out = map[string]any{}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(jsonable(out))
		})
	case CommentaryScreenshotPath:
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		s, ok := ch.session(q.Get("session"))
		if !ok {
			http.Error(w, "no such session", http.StatusNotFound)
			return
		}
		side, _ := strconv.Atoi(q.Get("max_side"))
		if side <= 0 || side > maxScreenshotSide {
			side = maxScreenshotSide
		}
		quality, _ := strconv.Atoi(q.Get("quality"))
		if quality <= 0 {
			quality = 70
		}
		params := map[string]any{"max_side": side, "format": "jpeg", "quality": quality}
		ch.forward(w, r, s, "screenshot_app", params, func(raw msgpack.RawMessage) {
			var out struct {
				Format string `msgpack:"format"`
				Data   []byte `msgpack:"data"`
			}
			if appchannel.UnpackParams(raw, &out) != nil || out.Format != "jpeg" || len(out.Data) == 0 {
				http.Error(w, "the app did not send a JPEG (an engine without commentary screenshots)", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(out.Data)
		})
	}
}

func (ch *commentaryHandler) forward(w http.ResponseWriter, r *http.Request, s appSession, method string, params any, ok func(msgpack.RawMessage)) {
	ctx, cancel := context.WithTimeout(r.Context(), commentaryCallTimeout)
	defer cancel()
	// serveCall checked the caller's credential: this is the owner's call.
	raw, err := s.Call(appchannel.WithOwner(ctx), method, params, commentaryCallTimeout)
	if err != nil {
		var rpc *appchannel.RPCError
		if errors.As(err, &rpc) && rpc.Code == appchannel.ErrCodeUnsupported {
			http.Error(w, "the app does not support "+method, http.StatusNotImplemented)
			return
		}
		if errors.As(err, &rpc) && rpc.Code == appchannel.ErrCodeOwnerOnly {
			http.Error(w, rpc.Message, http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	ok(raw)
}

// jsonable makes a msgpack-decoded value encodable as JSON.
func jsonable(v any) any {
	switch x := v.(type) {
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			if ks, ok := k.(string); ok {
				out[ks] = jsonable(e)
			}
		}
		return out
	case map[string]any:
		for k, e := range x {
			x[k] = jsonable(e)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = jsonable(e)
		}
		return x
	}
	return v
}

func (ch *commentaryHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !localauth.Trusted(r.Context()) {
		http.Error(w, "the commentary stream is for this Mac's owner: send "+localauth.Header, http.StatusForbidden)
		return
	}
	if ch.stream == nil {
		http.Error(w, "this daemon has no app channel", http.StatusServiceUnavailable)
		return
	}
	var after uint64
	if q := r.URL.Query(); q.Get("epoch") == ch.stream.Epoch() {
		n, err := strconv.ParseUint(q.Get("after"), 10, 64)
		if err != nil {
			http.Error(w, "after is a number", http.StatusBadRequest)
			return
		}
		after = n
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher := http.NewResponseController(w)
	enc := json.NewEncoder(w)
	flush := func() bool {
		err := flusher.Flush()
		return err == nil || errors.Is(err, http.ErrNotSupported)
	}
	if enc.Encode(map[string]any{"epoch": ch.stream.Epoch(), "after": after}) != nil || !flush() {
		return
	}
	for {
		events, lost, err := ch.stream.Wait(r.Context(), after)
		if err != nil {
			return
		}
		if lost > 0 {
			if enc.Encode(map[string]any{"lost": lost}) != nil {
				return
			}
			after += lost
		}
		for _, ev := range events {
			if enc.Encode(ev) != nil {
				return
			}
			after = ev.N
		}
		if !flush() {
			return
		}
	}
}
