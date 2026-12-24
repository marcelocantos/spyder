// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/rest"
	"github.com/marcelocantos/spyder/internal/verify"
)

// A feed a dashboard session opened ends when the session does, however it
// ends; one opened with the credential stays. These are the daemon's real
// long-lived responses, except the log stream, which needs a device
// (internal/rest).
func TestStreamsEndWithTheirSession(t *testing.T) {
	t.Setenv("SPYDER_OWNER_GATE", "")
	rh, cred := buildRoutes(t)
	ts := httptest.NewServer(rh)
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel) // before ts.Close, which waits for open streams

	post := func(path, token, body string) map[string]any {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set(localauth.Header, token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %s %v", path, resp.Status, out)
		}
		return out
	}
	newSession := func() string {
		code := post("/auth/ticket", cred, `{}`)["ticket"].(string)
		return post("/auth/redeem", "", `{"ticket":"`+code+`"}`)["session"].(string)
	}
	// Each returns a channel closed when the daemon ends the feed.
	get := func(path, token string) <-chan struct{} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
		req.Header.Set(localauth.Header, token)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %v %v", path, resp, err)
		}
		done := make(chan struct{})
		go func() { defer close(done); defer resp.Body.Close(); _, _ = io.Copy(io.Discard, resp.Body) }()
		return done
	}
	feeds := map[string]func(token string) <-chan struct{}{
		"the Verify feed": func(token string) <-chan struct{} {
			c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+verify.WSPath,
				&websocket.DialOptions{Subprotocols: []string{verify.WSProtocol, localauth.SubprotocolPrefix + token}})
			if err != nil {
				t.Fatalf("verify feed: %v", err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					if _, _, err := c.Read(ctx); err != nil {
						return
					}
				}
			}()
			return done
		},
		"the commentary stream": func(token string) <-chan struct{} { return get(rest.CommentaryPath, token) },
		"the MCP event stream":  func(token string) <-chan struct{} { return get("/mcp", token) },
	}
	ended := func(done <-chan struct{}, within time.Duration) bool {
		select {
		case <-done:
			return true
		case <-time.After(within):
			return false
		}
	}
	endings := []struct {
		name string
		end  func(token string)
	}{
		{"locked", func(token string) { post("/auth/lock", token, "") }},
		{"the session file deleted", func(string) {
			if err := os.Remove(localauth.SessionsPath()); err != nil {
				t.Fatal(err)
			}
		}},
	}
	owners := map[string]<-chan struct{}{}
	for name, open := range feeds {
		owners[name] = open(cred)
	}
	for _, e := range endings {
		for name, open := range feeds {
			token := newSession()
			done := open(token)
			if ended(done, 200*time.Millisecond) {
				t.Fatalf("%s ended by itself", name)
			}
			e.end(token)
			if !ended(done, 5*time.Second) {
				t.Errorf("%s: %s goes on", e.name, name)
			}
		}
	}
	for name, done := range owners {
		if ended(done, 100*time.Millisecond) {
			t.Errorf("%s opened with the credential ended too", name)
		}
	}
}
