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

package rest

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/localauth"
)

// CommentaryPath is the URL path of the commentary stream.
const CommentaryPath = Prefix + "commentary_stream"

type commentaryHandler struct {
	stream *appchannel.CommentaryStream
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
