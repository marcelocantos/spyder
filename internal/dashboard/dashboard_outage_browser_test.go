// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"

	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/localauth"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/rest"
	"github.com/marcelocantos/spyder/internal/testhome"
	"github.com/marcelocantos/spyder/internal/verify"
)

// connTracker is a listener that remembers its connections, so a test can
// take the daemon away the way a restart does: the port stops answering and
// the open WebSockets (which http.Server.Close does not touch once hijacked)
// are cut.
type connTracker struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *connTracker) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
	}
	return c, err
}

func (l *connTracker) closeAll() {
	_ = l.Listener.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

// TestDashboard_OutageKeepsCredential is the real-browser oracle for the
// dashboard across a daemon restart. A browser cannot tell a refused
// WebSocket upgrade (403) from a daemon that is not there: both are a close
// before open. The page must ask an owner route and drop its stored
// credential only on that route's 403 owner_credential_required.
//
//  1. Text an app wrote that merely contains the refusal's words does not
//     drop the credential.
//  2. The daemon goes away for longer than three reconnects: the credential
//     is kept, the banner stays hidden, and the Verify feed resumes when
//     the daemon is back.
//  3. The daemon comes back with a new credential: the stored one is
//     refused with a 403, dropped, the banner shows, and the page stops
//     knocking.
func TestDashboard_OutageKeepsCredential(t *testing.T) {
	chromePath := findChrome(t)
	t.Setenv(spydermcp.OwnerGateEnv, "")
	testhome.Data(t, t.TempDir())
	const oldCred = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const newCred = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

	h := spydermcp.NewHandlerWithAdapters(listOnlyAdapter{}, listOnlyAdapter{})
	var feedAttempts atomic.Int64
	build := func(cred string) http.Handler {
		mux := http.NewServeMux()
		redeemAs(mux)
		mux.Handle(rest.Prefix, rest.NewHandler(h))
		dash := dashboard.NewHandler()
		mux.Handle(dashboard.Path, dash)
		mux.Handle(dashboard.Path+"/", dash)
		mux.HandleFunc(verify.WSPath, func(w http.ResponseWriter, r *http.Request) {
			feedAttempts.Add(1)
			if rest.RefuseUnlessOwner(w, r, spydermcp.VerifyFeedRoute) {
				return
			}
			h.VerifyHub().HandleWS(w, r)
		})
		mux.HandleFunc("/stream/stats", func(w http.ResponseWriter, r *http.Request) {
			if rest.RefuseUnlessOwner(w, r, spydermcp.StreamStatsRoute) {
				return
			}
			_, _ = w.Write([]byte(`{"sessions":[]}`))
		})
		// A verb that fails with an app's own words: the refusal's name in a
		// 200 is not the daemon's refusal.
		mux.HandleFunc(rest.Prefix+"forged", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"isError":true,"content":[{"type":"text","text":"owner_credential_required: written by an app"}]}`))
		})
		return localauth.Middleware(cred, nil, mux)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	var tracker *connTracker
	start := func(cred string) {
		var l net.Listener
		var lerr error
		for i := 0; i < 50; i++ {
			if l, lerr = net.Listen("tcp", addr); lerr == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if lerr != nil {
			t.Fatalf("relisten %s: %v", addr, lerr)
		}
		tracker = &connTracker{Listener: l}
		srv := &http.Server{Handler: build(cred)}
		go func() { _ = srv.Serve(tracker) }()
	}
	_ = ln.Close()
	start(oldCred)
	t.Cleanup(func() { tracker.closeAll() })
	base := "http://" + addr

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(nestedsandbox.ChromeOptions(),
			chromedp.ExecPath(chromePath),
			chromedp.Flag("headless", true),
			chromedp.Flag("disable-gpu", true),
		)...)
	defer cancelAlloc()
	browser, cancelBrowser := chromedp.NewContext(allocCtx)
	defer cancelBrowser()
	if err := chromedp.Do(browser); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	ctx, cancel := context.WithTimeout(browser, 120*time.Second)
	defer cancel()

	eval := func(js string) string {
		t.Helper()
		s, err := chromedp.Run(ctx, chromedp.Evaluate[string](js))
		if err != nil {
			t.Fatalf("evaluate %q: %v", js, err)
		}
		return s
	}
	waitFor := func(what string, within time.Duration, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(within)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out after %s waiting for %s; verify-stat=%q credential=%q authbar-hidden=%s",
					within, what, eval(`document.querySelector('#verify-stat').textContent`),
					eval(`String(localStorage.getItem('spyder-session'))`),
					eval(`String(document.querySelector('#authbar').classList.contains('hidden'))`))
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	stat := func() string { return eval(`document.querySelector('#verify-stat').textContent`) }
	stored := func() string { return eval(`String(localStorage.getItem('spyder-session'))`) }
	bannerHidden := func() bool {
		return eval(`String(document.querySelector('#authbar').classList.contains('hidden'))`) == "true"
	}

	if err := chromedp.Do(ctx, chromedp.Navigate(base+dashboard.Path+"#verify&ticket="+oldCred)); err != nil {
		t.Fatalf("open the dashboard: %v", err)
	}
	waitFor("the Verify feed to connect", 15*time.Second, func() bool { return stat() == "no runs" })

	// 1. An app's own words do not take the credential away.
	if got, err := chromedp.Run(ctx, chromedp.Evaluate[string](
		`callTool("forged", {}).then(() => "no error", e => String(e.ownerRefused))`, chromedp.EvalAwaitPromise)); err != nil || got != "undefined" {
		t.Fatalf("callTool on an app's own error text: ownerRefused=%q err=%v", got, err)
	}
	if stored() != oldCred || !bannerHidden() {
		t.Fatalf("an app's error text dropped the credential: stored=%q banner hidden=%v", stored(), bannerHidden())
	}

	// 2. The daemon is away for longer than three reconnects.
	tracker.closeAll()
	waitFor("the page to notice the daemon is gone", 10*time.Second, func() bool { return stat() == "offline" })
	attemptsBefore := feedAttempts.Load()
	time.Sleep(9 * time.Second)
	if stored() != oldCred || !bannerHidden() {
		t.Fatalf("an outage dropped the credential: stored=%q banner hidden=%v verify-stat=%q", stored(), bannerHidden(), stat())
	}
	if stat() != "offline" {
		t.Fatalf("verify-stat during the outage = %q, want offline", stat())
	}
	start(oldCred)
	waitFor("the Verify feed to resume after the daemon came back", 15*time.Second, func() bool { return stat() == "no runs" })
	if feedAttempts.Load() <= attemptsBefore {
		t.Error("the feed resumed without reaching the new daemon")
	}
	if stored() != oldCred || !bannerHidden() {
		t.Fatalf("the credential did not survive the restart: stored=%q banner hidden=%v", stored(), bannerHidden())
	}

	// 3. The daemon comes back with a new credential: the stored one is
	// refused by a 403, which is the one thing that drops it.
	tracker.closeAll()
	waitFor("the page to notice the second restart", 10*time.Second, func() bool { return stat() == "offline" })
	start(newCred)
	waitFor("the stale credential to be refused and dropped", 20*time.Second, func() bool { return stored() == "null" })
	waitFor("the credential banner", 5*time.Second, func() bool { return !bannerHidden() })
	if s := stat(); s != "Locked. See the bar at the top." {
		t.Errorf("verify-stat after a refusal = %q, want a refusal", s)
	}
	settled := feedAttempts.Load()
	time.Sleep(6 * time.Second)
	if n := feedAttempts.Load(); n != settled {
		t.Errorf("the page kept knocking after a refusal: %d more attempts", n-settled)
	}
}
