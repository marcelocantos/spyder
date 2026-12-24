// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/marcelocantos/spyder/internal/daemon"
	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/paths"
)

// What `spyder dashboard` writes, opened by a real browser against the
// daemon's own handler, unlocks the page; and nothing the browser keeps on
// disk, its history included, holds the credential.
func TestDashboardLaunchFileUnlocksThePage(t *testing.T) {
	const chrome = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	if _, err := os.Stat(chrome); err != nil {
		t.Skip("no Chrome")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv(paths.DataDirEnv, t.TempDir())
	t.Setenv("SPYDER_OWNER_GATE", "")
	var background sync.WaitGroup
	handler, _, _, logs, apps := daemon.Build(daemon.Config{Version: "test", Background: &background})
	t.Cleanup(func() { apps.Close(); logs.Close(); background.Wait() })
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv(daemonURLEnv, srv.URL)

	hdr, err := localAuthHeader()
	if err != nil {
		t.Fatal(err)
	}
	ticket, target, err := dashboardTicket(srv.URL+dashboard.Path, hdr)
	if err != nil {
		t.Fatal(err)
	}
	page, err := dashboardLaunchPage(target, ticket)
	if err != nil {
		t.Fatal(err)
	}
	launch := filepath.Join(t.TempDir(), "dashboard-open.html")
	if err := localauth.WritePrivate(launch, page); err != nil {
		t.Fatal(err)
	}

	profile := t.TempDir()
	alloc, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(chrome), chromedp.UserDataDir(profile))...)
	defer cancelAlloc()
	tab, cancelTab := chromedp.NewContext(alloc)
	defer cancelTab()
	if err := chromedp.Do(tab); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	ctx, cancel := context.WithTimeout(tab, 30*time.Second)
	defer cancel()
	if err := chromedp.Do(ctx, chromedp.Navigate("file://"+launch)); err != nil {
		t.Fatal(err)
	}
	var session string
	for session == "" {
		// The first tries may land on the launch file, which has no storage.
		session, err = chromedp.Run(ctx, chromedp.Evaluate[string](
			`(() => { try { return localStorage.getItem('spyder-session') || ''; } catch (e) { return ''; } })()`))
		if ctx.Err() != nil {
			t.Fatalf("the page never got a session: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/stream/stats", nil)
	req.Header.Set(localauth.Header, session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("the page's session is refused: %s", resp.Status)
	}
	cancelTab()
	cancelAlloc() // waits for Chrome to end, its files written

	cred := hdr.Get(localauth.Header)
	_ = filepath.WalkDir(profile, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), cred) {
				t.Errorf("Chrome keeps the credential in %s", d.Name())
			}
		}
		return nil
	})
}
