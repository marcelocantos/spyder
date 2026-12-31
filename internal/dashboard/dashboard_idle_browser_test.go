// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"

	"github.com/marcelocantos/spyder/internal/dashboard"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/rest"
	"github.com/marcelocantos/spyder/internal/testhome"
	"github.com/marcelocantos/spyder/internal/vdevidle"
)

const idleSimUDID = "0A1B2C3D-0000-1111-2222-333344445555"

// TestDashboard_IdleTabInRealBrowser is the real-browser oracle for the
// Idle halt tab (🎯T308): each running emulator and simulator shows with
// its verdict, memory and last use, Keep 2h sets a keep-alive that the
// tab then lists, and the tab fits a phone without horizontal scroll.
func TestDashboard_IdleTabInRealBrowser(t *testing.T) {
	chromePath := findChrome(t)
	testhome.Data(t, t.TempDir())

	h := spydermcp.NewHandlerWithAdapters(listOnlyAdapter{}, listOnlyAdapter{})
	ps := "1 0 0:01.00 1000 /sbin/launchd\n" +
		"101 1 10:00.00 2500000 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd spyder_fold -no-window\n" +
		"200 1 0:02.00 30000 launchd_sim /Users/x/Library/Developer/CoreSimulator/Devices/" + idleSimUDID + "/data/var/run/launchd_bootstrap.plist\n"
	host := vdevidle.Host{
		PS: func(context.Context) (string, error) { return ps, nil },
		SimNames: func(context.Context) (map[string]string, error) {
			return map[string]string{idleSimUDID: "iPhone 17"}, nil
		},
		EmulatorSerials: func(context.Context) (map[string]string, error) {
			return map[string]string{"spyder_fold": "emulator-5554"}, nil
		},
		Footprint: func(pid int) (int64, bool) { return 300 << 20, true },
	}
	dir := t.TempDir()
	w := h.NewIdleHaltWatcher(vdevidle.Config{KeepPath: filepath.Join(dir, "keep.json")}, host, nil, nil)
	w.Tick(context.Background())

	mux := http.NewServeMux()
	mux.Handle(rest.Prefix, rest.NewHandler(h))
	dash := dashboard.NewHandler()
	mux.Handle(dashboard.Path, dash)
	mux.Handle(dashboard.Path+"/", dash)
	srv := httptest.NewServer(mux)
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
	// Start the browser on a context with no deadline: the context that
	// starts it owns it, and starting Chrome on a loaded host can take
	// longer than any one step's deadline allows.
	if err := chromedp.Do(browser); err != nil {
		t.Fatalf("start browser: %v", err)
	}

	for _, vp := range []struct {
		name          string
		width, height int64
	}{
		{"desktop", 1440, 900},
		{"phone", 375, 812},
	} {
		ctx, cancel := context.WithTimeout(browser, 120*time.Second)
		defer cancel()
		if err := chromedp.Do(ctx,
			chromedp.EmulateViewport(vp.width, vp.height),
			chromedp.Navigate(srv.URL+dashboard.Path+"?vp="+vp.name+"#idle"),
			chromedp.WaitVisible(`#idle-body .idle-keep`),
		); err != nil {
			t.Fatalf("%s: open idle tab: %v", vp.name, err)
		}
		if dir := os.Getenv("SPYDER_DASHBOARD_SHOTS"); dir != "" {
			if png, err := chromedp.Run(ctx, chromedp.FullScreenshot(100)); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "idle-"+vp.name+".png"), png, 0o644)
			}
		}
		text, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('#idle-body').innerText`))
		if err != nil {
			t.Fatalf("%s: table text: %v", vp.name, err)
		}
		for _, want := range []string{"spyder_fold (emulator-5554)", "iPhone 17 (" + idleSimUDID + ")", "in_use", "300 MB", "first seen", "headless", "Keep 2h"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: table missing %q: %q", vp.name, want, text)
			}
		}
		overflow, err := chromedp.Run(ctx, chromedp.Evaluate[int](`(() => {
  const root = document.documentElement;
  let worst = Math.max(0, root.scrollWidth - root.clientWidth);
  for (const el of document.querySelectorAll("#tab-idle, .main, .content")) {
    const o = el.scrollWidth - el.clientWidth;
    if (o > worst) worst = o;
  }
  return worst;
})()`))
		if err != nil {
			t.Fatalf("%s: overflow measure: %v", vp.name, err)
		}
		if overflow > 0 {
			t.Errorf("%s: horizontal page overflow %dpx in the idle tab", vp.name, overflow)
		}
	}

	// Keep 2h on the simulator lists a keep-alive and exempts it.
	ctx, cancel := context.WithTimeout(browser, 120*time.Second)
	defer cancel()
	if err := chromedp.Do(ctx,
		chromedp.EmulateViewport(1440, 900),
		chromedp.Navigate(srv.URL+dashboard.Path+"#idle"),
		chromedp.WaitVisible(`#idle-body .idle-keep[data-device="`+idleSimUDID+`"]`),
		chromedp.Click(`#idle-body .idle-keep[data-device="`+idleSimUDID+`"]`),
		chromedp.WaitVisible(`#idle-keeps .idle-unkeep`),
	); err != nil {
		t.Fatalf("keep: %v", err)
	}
	keeps := w.Status().Keeps
	if len(keeps) != 1 || keeps[0].Device != idleSimUDID || keeps[0].Until.IsZero() {
		t.Fatalf("keep-alives after Keep 2h: %+v", keeps)
	}
	w.Tick(context.Background())
	for _, d := range w.Status().Devices {
		if d.ID == idleSimUDID && !strings.HasPrefix(d.Verdict, "exempt: keep-alive") {
			t.Errorf("kept simulator verdict %q", d.Verdict)
		}
	}
}
