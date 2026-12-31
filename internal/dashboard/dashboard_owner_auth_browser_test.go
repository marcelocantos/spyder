// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"

	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/localauth"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/rest"
	"github.com/marcelocantos/spyder/internal/testhome"
	"github.com/marcelocantos/spyder/internal/vdevidle"
)

// TestDashboard_OwnerCredentialFromFragment is the real-browser oracle for
// the dashboard's credential: with the gate on, the idle tab (an owner
// verb) is refused and the page says how to get through; opened as
// `spyder dashboard` opens it, with a one-time code in the URL fragment,
// the tab works, the code leaves the address bar at once, and a
// later visit without the fragment still works.
func TestDashboard_OwnerCredentialFromFragment(t *testing.T) {
	chromePath := findChrome(t)
	t.Setenv(spydermcp.OwnerGateEnv, "")
	testhome.Data(t, t.TempDir())
	const cred = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	h := spydermcp.NewHandlerWithAdapters(listOnlyAdapter{}, listOnlyAdapter{})
	host := vdevidle.Host{
		PS: func(context.Context) (string, error) {
			return "1 0 0:01.00 1000 /sbin/launchd\n200 1 0:02.00 30000 launchd_sim /Users/x/Library/Developer/CoreSimulator/Devices/" + idleSimUDID + "/data/var/run/launchd_bootstrap.plist\n", nil
		},
		SimNames: func(context.Context) (map[string]string, error) {
			return map[string]string{idleSimUDID: "iPhone 17"}, nil
		},
		EmulatorSerials: func(context.Context) (map[string]string, error) { return map[string]string{}, nil },
		Footprint:       func(int) (int64, bool) { return 300 << 20, true },
	}
	w := h.NewIdleHaltWatcher(vdevidle.Config{KeepPath: filepath.Join(t.TempDir(), "keep.json")}, host, nil, nil)
	w.Tick(context.Background())

	mux := http.NewServeMux()
	redeemAs(mux)
	mux.Handle(rest.Prefix, rest.NewHandler(h))
	dash := dashboard.NewHandler()
	mux.Handle(dashboard.Path, dash)
	mux.Handle(dashboard.Path+"/", dash)
	var sawCredInURL bool
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.String(), cred) {
			sawCredInURL = true
		}
		localauth.Middleware(cred, nil, mux).ServeHTTP(rw, r)
	}))
	t.Cleanup(srv.Close)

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

	// Without the credential: refused, and the banner says what to run.
	if err := chromedp.Do(ctx,
		chromedp.Navigate(srv.URL+dashboard.Path+"#idle"),
		chromedp.WaitVisible(`#authbar`),
	); err != nil {
		t.Fatalf("idle tab without the credential: %v", err)
	}
	stat, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('#idle-stat').innerText`))
	if stat != "Locked. See the bar at the top." {
		t.Errorf("idle tab without the credential says %q", stat)
	}

	// As `spyder dashboard` opens it: a fresh page load.
	if err := chromedp.Do(ctx,
		chromedp.Navigate("about:blank"),
		chromedp.Navigate(srv.URL+dashboard.Path+"#idle&ticket="+cred),
		chromedp.WaitVisible(`#idle-body .idle-keep`),
	); err != nil {
		t.Fatalf("idle tab with the credential in the fragment: %v", err)
	}
	href, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`location.href`))
	if strings.Contains(href, cred) || !strings.HasSuffix(href, "#idle") {
		t.Errorf("address after load is %q: the credential must leave it and the tab stay", href)
	}
	hidden, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.querySelector('#authbar').classList.contains('hidden')`))
	if !hidden {
		t.Error("the credential banner shows although the credential was given")
	}

	// A later visit without the fragment uses the stored credential.
	if err := chromedp.Do(ctx,
		chromedp.Navigate(srv.URL+dashboard.Path+"#idle"),
		chromedp.WaitVisible(`#idle-body .idle-keep`),
	); err != nil {
		t.Fatalf("idle tab on a later visit: %v", err)
	}
	if sawCredInURL {
		t.Error("the credential reached the server in a URL")
	}
}
