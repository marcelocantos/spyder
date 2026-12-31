// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"

	"github.com/marcelocantos/spyder/internal/daemon"
	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/passkey"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// `spyder dashboard` itself, its page opened by a real browser against the
// daemon's own handler, unlocks the dashboard and clears the credential that
// released versions left in the storage of http://127.0.0.1:PORT, whether the
// dashboard then lives at localhost (passkeys on) or stays where it was.
// Nothing the browser keeps on disk, its history included, holds the
// credential.
func TestDashboardCommandUnlocksAndClearsTheOldCredential(t *testing.T) {
	const chrome = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	if _, err := os.Stat(chrome); err != nil {
		t.Skip("no Chrome")
	}
	for name, atLocalhost := range map[string]bool{"passkeys on": true, "passkeys off": false} {
		t.Run(name, func(t *testing.T) { testDashboardCommand(t, chrome, atLocalhost) })
	}
}

func testDashboardCommand(t *testing.T, chrome string, atLocalhost bool) {
	testhome.Data(t, t.TempDir())
	t.Setenv("SPYDER_OWNER_GATE", "")
	var background sync.WaitGroup
	handler, _, _, logs, apps := daemon.Build(daemon.Config{Version: "test", Background: &background})
	t.Cleanup(func() { apps.Close(); logs.Close(); background.Wait() })
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv(daemonURLEnv, srv.URL)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	want := srv.URL
	if atLocalhost {
		handler.(interface{ Passkeys() *passkey.Service }).Passkeys().Enable(port)
		want = "http://localhost:" + port
	}

	profile := t.TempDir()
	alloc, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(nestedsandbox.ChromeOptions(), chromedp.ExecPath(chrome), chromedp.UserDataDir(profile))...)
	defer cancelAlloc()
	tab, cancelTab := chromedp.NewContext(alloc)
	defer cancelTab()
	if err := chromedp.Do(tab); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	ctx, cancel := context.WithTimeout(tab, 30*time.Second)
	defer cancel()
	eval := func(js string) string {
		// A page that is moving on answers with an error; the caller asks again.
		v, _ := chromedp.Run(ctx, chromedp.Evaluate[string](
			`(() => { try { return String(`+js+`); } catch (e) { return ''; } })()`))
		return v
	}
	visit := func(url string) {
		if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
			t.Fatalf("open %s: %v", url, err)
		}
	}
	// What a released version left behind, at the address its command opened.
	visit(srv.URL + dashboard.ScriptPath)
	eval(`localStorage.setItem('spyder-local-auth', 'left by an old version')`)

	// The command, with an `open` that keeps what it was asked to open. PATH
	// holds nothing else that could reach a real browser.
	bin, opened := t.TempDir(), filepath.Join(t.TempDir(), "opened.html")
	if err := os.WriteFile(filepath.Join(bin, "open"), []byte("#!/bin/sh\nexec /bin/cp \"$1\" \"$SPYDER_TEST_OPENED\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/bin")
	t.Setenv("SPYDER_TEST_OPENED", opened)
	if p, err := exec.LookPath("open"); err != nil || p != filepath.Join(bin, "open") {
		t.Fatalf("open is %q %v, not the test's", p, err)
	}
	life := dashboardLaunchFileLife
	dashboardLaunchFileLife = time.Second
	defer func() { dashboardLaunchFileLife = life }()
	runDashboard(nil)

	visit("file://" + opened)
	const unlocked = `location.origin + ' ' + !!localStorage.getItem('spyder-session') + ' ' + !document.querySelector('#keys-open').classList.contains('hidden')`
	for eval(unlocked) != want+" true true" {
		if ctx.Err() != nil {
			t.Fatalf("the page never unlocked at %s: %q at %s", want, eval(unlocked), eval(`location.href`))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if href := eval(`location.href`); href != want+dashboard.Path {
		t.Errorf("the page is at %s, want %s: the code stays in the address", href, want+dashboard.Path)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/stream/stats", nil)
	req.Header.Set(localauth.Header, eval(`localStorage.getItem('spyder-session')`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("the page's session is refused: %s", resp.Status)
	}
	visit(srv.URL + dashboard.ScriptPath)
	if got := eval(`localStorage.getItem('spyder-local-auth')`); got != "null" {
		t.Errorf("%s still holds what an old version stored there: %q", srv.URL, got)
	}
	cancelTab()
	cancelAlloc() // waits for Chrome to end, its files written

	cred, err := localauth.Read(localauth.Path())
	if err != nil {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(profile, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), cred) {
				t.Errorf("Chrome keeps the credential in %s", d.Name())
			}
		}
		return nil
	})
}
