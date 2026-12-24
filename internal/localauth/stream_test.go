// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package localauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// Only a response that streams is cut off when its session ends: a call that
// answers once runs to its end, and a feed that starts after the session
// ended is cut off at its first flush.
func TestOnlyStreamsEndWithTheirSession(t *testing.T) {
	s := NewSessions(filepath.Join(t.TempDir(), "sessions.json"), "cred")
	run := func(h func(w http.ResponseWriter, r *http.Request)) {
		t.Helper()
		token, err := s.Mint("key")
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(Header, token)
		Middleware("cred", s, http.HandlerFunc(h)).ServeHTTP(httptest.NewRecorder(), req)
	}
	end := func() {
		if err := s.EndByKey("key", ""); err != nil {
			t.Fatal(err)
		}
	}
	ended := func(ctx context.Context, within time.Duration) bool {
		select {
		case <-ctx.Done():
			return true
		case <-time.After(within):
			return false
		}
	}
	run(func(_ http.ResponseWriter, r *http.Request) {
		end()
		if ended(r.Context(), 2*sessionRecheck) {
			t.Error("a call that answers once was stopped")
		}
	})
	run(func(w http.ResponseWriter, r *http.Request) {
		end()
		w.(http.Flusher).Flush()
		if r.Context().Err() == nil {
			t.Error("a feed that started after the end goes on")
		}
	})
	run(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatal(err)
		}
		if ended(r.Context(), 100*time.Millisecond) {
			t.Error("a live session's feed ended")
		}
		end()
		if !ended(r.Context(), 5*time.Second) {
			t.Error("the feed goes on")
		}
	})

	// No key named is not "every session a code opened".
	token, err := s.Mint("")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EndByKey("", ""); err == nil || s.check(token) == "" {
		t.Errorf("EndByKey with no key: %v, session live %v", err, s.check(token) != "")
	}
}
