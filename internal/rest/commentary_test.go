// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/localauth"
)

// What a microphone heard is not served to a caller that has not proved it
// is the daemon's owner.
func TestCommentaryStreamNeedsLocalAuth(t *testing.T) {
	m := appchannel.NewManager()
	t.Cleanup(m.Close)
	h := &commentaryHandler{stream: m.Commentary()}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, CommentaryPath, nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d without the credential, want 403", w.Code)
	}
}

// The calls back to an app (a lease, a screenshot) are the owner's too.
func TestCommentaryCallsNeedLocalAuth(t *testing.T) {
	m := appchannel.NewManager()
	t.Cleanup(m.Close)
	h := &commentaryHandler{stream: m.Commentary(), session: managerSessions(m)}
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPost, CommentaryHeardPath, strings.NewReader(`{"session":"x","ready":true}`)),
		httptest.NewRequest(http.MethodGet, CommentaryScreenshotPath+"?session=x", nil),
	} {
		w := httptest.NewRecorder()
		h.serveCall(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: status %d without the credential, want 403", r.Method, r.URL.Path, w.Code)
		}
	}
}

type fakeAppSession struct {
	method string
	params any
	result any
}

func (f *fakeAppSession) Call(_ context.Context, method string, params any, _ time.Duration) (msgpack.RawMessage, error) {
	f.method, f.params = method, params
	return msgpack.Marshal(f.result)
}

// A lease reaches the app as commentary_heard; a screenshot comes back as
// the app's JPEG, asked for small.
func TestCommentaryCallsReachTheApp(t *testing.T) {
	app := &fakeAppSession{result: map[string]any{"mark": "listening"}}
	h := &commentaryHandler{session: func(id string) (appSession, bool) { return app, id == "s1" }}
	trusted := func(r *http.Request) *http.Request { return r.WithContext(localauth.WithTrusted(r.Context())) }

	w := httptest.NewRecorder()
	h.serveCall(w, trusted(httptest.NewRequest(http.MethodPost, CommentaryHeardPath,
		strings.NewReader(`{"session":"s1","ready":true,"ttl_ms":3000}`))))
	if w.Code != http.StatusOK || app.method != "commentary_heard" || !strings.Contains(w.Body.String(), "listening") {
		t.Fatalf("heard: %d %q, app called %q", w.Code, w.Body.String(), app.method)
	}
	if p := app.params.(map[string]any); p["ready"] != true || p["ttl_ms"] != 3000 {
		t.Errorf("heard params = %v", p)
	}

	// A lease is passed on for no longer than the app honours.
	for asked, want := range map[string]int{"999999999": appchannel.MaxLeaseTTLMS, "-5": 0} {
		h.serveCall(httptest.NewRecorder(), trusted(httptest.NewRequest(http.MethodPost, CommentaryHeardPath,
			strings.NewReader(`{"session":"s1","ready":true,"ttl_ms":`+asked+`}`))))
		if p := app.params.(map[string]any); p["ttl_ms"] != want {
			t.Errorf("ttl_ms %s was passed on as %v, want %d", asked, p["ttl_ms"], want)
		}
	}

	w = httptest.NewRecorder()
	h.serveCall(w, trusted(httptest.NewRequest(http.MethodPost, CommentaryHeardPath, strings.NewReader(`{"session":"gone","ready":true}`))))
	if w.Code != http.StatusNotFound {
		t.Errorf("a lease for a gone session: %d, want 404", w.Code)
	}

	app.result = map[string]any{"format": "jpeg", "data": []byte{0xff, 0xd8, 0xff}}
	w = httptest.NewRecorder()
	h.serveCall(w, trusted(httptest.NewRequest(http.MethodGet, CommentaryScreenshotPath+"?session=s1&max_side=99999", nil)))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" || w.Body.Len() != 3 {
		t.Fatalf("screenshot: %d %q %d bytes", w.Code, w.Header().Get("Content-Type"), w.Body.Len())
	}
	if p := app.params.(map[string]any); app.method != "screenshot_app" || p["format"] != "jpeg" || p["max_side"] != maxScreenshotSide {
		t.Errorf("screenshot asked %q %v", app.method, p)
	}
}
