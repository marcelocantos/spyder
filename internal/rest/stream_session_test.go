// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package rest_test

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/localauth"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/rest"
)

// liveStreamAdapter is a device that keeps logging until it is told to stop.
type liveStreamAdapter struct {
	stubStreamAdapter
	stopped chan struct{}
}

func (a *liveStreamAdapter) LogStream(ctx context.Context, _ string, _ device.LogFilter, out chan<- device.LogLine) error {
	defer close(a.stopped)
	for {
		select {
		case out <- device.LogLine{Message: "tick"}:
		case <-ctx.Done():
			return nil
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			return nil
		}
	}
}

// A log stream a dashboard session opened ends when the session does, and
// the device's log is no longer read.
func TestLogStreamEndsWithItsSession(t *testing.T) {
	t.Setenv("SPYDER_OWNER_GATE", "")
	sessions := localauth.NewSessions(filepath.Join(t.TempDir(), "sessions.json"), "cred")
	token, err := sessions.Mint("key")
	if err != nil {
		t.Fatal(err)
	}
	stub := &liveStreamAdapter{stopped: make(chan struct{})}
	ts := httptest.NewServer(localauth.Middleware("cred", sessions, rest.NewHandler(spydermcp.NewHandlerWithAdapters(stub, nil))))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+rest.StreamPath,
		strings.NewReader(`{"device":"00008103-001122334455667A"}`))
	req.Header.Set(localauth.Header, token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := bufio.NewReader(resp.Body)
	if line, err := body.ReadString('\n'); err != nil || !strings.Contains(line, "tick") {
		t.Fatalf("first line: %q %v", line, err)
	}
	if err := sessions.EndByKey("key", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, body); ctx.Err() != nil || err != nil {
		t.Fatalf("the stream went on: %v %v", err, ctx.Err())
	}
	select {
	case <-stub.stopped:
	case <-time.After(5 * time.Second):
		t.Error("the device's log is still being read")
	}
}
