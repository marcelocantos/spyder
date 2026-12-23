// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A webhook URL is a bearer credential. Whatever goes wrong posting to
// it, the error (which callers store and list) names neither the URL nor
// its secret, and a redirect is not followed.
func TestPostNeverLeaksTheURLOrFollowsRedirects(t *testing.T) {
	const secret = "s3cr3t-t0ken-abcdef"
	var redirectedHits atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirectedHits.Add(1) }))
	defer elsewhere.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/ok/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Spyder-Event-ID") != "ev1" {
			t.Errorf("headers: %v", r.Header)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/redirect/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/stolen", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/echo/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad token "+r.URL.Path, http.StatusForbidden)
	})
	mux.HandleFunc("/slow/", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	ctx := context.Background()
	if err := Post(ctx, srv.URL+"/ok/"+secret, "ev1", []byte(`{}`)); err != nil {
		t.Fatalf("a good webhook failed: %v", err)
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	for name, tc := range map[string]struct {
		ctx context.Context
		url string
	}{
		"refused connection": {ctx, closedURL + "/hook/" + secret},
		"redirect":           {ctx, srv.URL + "/redirect/" + secret},
		"echoing receiver":   {ctx, srv.URL + "/echo/" + secret},
		"timeout":            {short, srv.URL + "/slow/" + secret},
		"malformed":          {ctx, "http://%zz/" + secret},
	} {
		err := Post(tc.ctx, tc.url, "ev1", []byte(`{}`))
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		for _, leak := range []string{secret, "127.0.0.1", "/hook/", "http://"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("%s: the error leaks %q: %v", name, leak, err)
			}
		}
	}
	if n := redirectedHits.Load(); n != 0 {
		t.Errorf("a redirect was followed %d times", n)
	}
}
