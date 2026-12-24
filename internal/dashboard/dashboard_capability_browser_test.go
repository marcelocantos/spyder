// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/marcelocantos/spyder/internal/dashboard"
)

// TestDashboard_LockedAndUnsupported renders the two states the owner sees
// as words rather than errors: a tab without the credential says one thing
// to do, with the command set apart and a Copy button; an app that lacks a
// method gets one plain line, and the method is never called.
// SPYDER_SHOT_DIR, when set, receives screenshots of each state.
func TestDashboard_LockedAndUnsupported(t *testing.T) {
	chromePath := findChrome(t)
	var locked atomic.Bool
	var badCalls atomic.Int32
	locked.Store(true)

	reply := func(w http.ResponseWriter, v any) {
		text, _ := json.Marshal(v)
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}})
	}
	mux := http.NewServeMux()
	dash := dashboard.NewHandler()
	mux.Handle(dashboard.Path, dash)
	mux.Handle(dashboard.Path+"/", dash)
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
		case "app_channel_list":
			reply(w, map[string]any{"listeners": []any{map[string]any{"sessions": []any{map[string]any{
				"session_id": "8a714e68a76a3812", "app_name": "Stock Cars", "methods": []string{"ping", "quit"},
			}}}}})
		case "app_tweak_list", "app_screenshot", "app_state_slices":
			badCalls.Add(1)
			http.Error(w, "called a method the app lacks", http.StatusInternalServerError)
		case "app_log_get":
			if locked.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"owner_credential_required","message":"long internal text"}`))
				return
			}
			reply(w, map[string]any{"lines": []any{}})
		default:
			reply(w, map[string]any{})
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(chromedp.DefaultExecAllocatorOptions[:],
			chromedp.ExecPath(chromePath),
			chromedp.Flag("headless", true),
			chromedp.Flag("disable-gpu", true),
			chromedp.WindowSize(1200, 600),
		)...)
	defer cancelAlloc()
	browser, cancelBrowser := chromedp.NewContext(allocCtx)
	defer cancelBrowser()
	if err := chromedp.Do(browser); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	ctx, cancel := context.WithTimeout(browser, 60*time.Second)
	defer cancel()

	shot := func(name string) {
		dir := os.Getenv("SPYDER_SHOT_DIR")
		if dir == "" {
			return
		}
		png, err := chromedp.Run(ctx, chromedp.CaptureScreenshot())
		if err != nil {
			t.Fatalf("screenshot %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".png"), png, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	text := func(sel string) string {
		s, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('`+sel+`').innerText`))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	if err := chromedp.Do(ctx, chromedp.Navigate(srv.URL+dashboard.Path)); err != nil {
		t.Fatalf("open: %v", err)
	}
	// The list redraws as it polls, so find and click the row in one step.
	for {
		clicked, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => { const a = document.querySelector('.app'); if (a) a.click(); return !!a; })()`))
		if err != nil {
			t.Fatalf("app list: %v", err)
		}
		if clicked {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := chromedp.Do(ctx,
		chromedp.WaitVisible(`#tw-empty`),
	); err != nil {
		t.Fatalf("select an app without tweaks: %v", err)
	}
	if got := text("#tw-empty"); got != "This build of Stock Cars has no tweaks." {
		t.Errorf("tweaks panel says %q", got)
	}
	if got := text("#shot-wrap"); got != "This build of Stock Cars can't send screenshots." {
		t.Errorf("screen panel says %q", got)
	}
	shot("no-tweaks")

	if err := chromedp.Do(ctx,
		chromedp.Click(`.tab[data-tab="state"]`),
		chromedp.WaitVisible(`#state-slices .muted`),
		chromedp.Click(`.tab[data-tab="logs"]`),
		chromedp.WaitVisible(`#auth-copy`),
	); err != nil {
		t.Fatalf("locked log tab: %v", err)
	}
	if got := text("#log-stat"); got != "Locked. See the bar at the top." {
		t.Errorf("locked log tab says %q", got)
	}
	if got := text("#auth-cmd"); got != "spyder dashboard" {
		t.Errorf("command is %q", got)
	}
	shot("locked")

	// Unlocking in another tab unlocks this one.
	locked.Store(false)
	if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`localStorage.setItem('spyder-local-auth', 'ab'.repeat(32));
		window.dispatchEvent(new StorageEvent('storage', {key: 'spyder-local-auth'})); true`)); err != nil {
		t.Fatalf("store as another tab would: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitNotVisible(`#authbar`)); err != nil {
		t.Fatalf("unlock from another tab: %v", err)
	}
	shot("unlocked")
	if n := badCalls.Load(); n != 0 {
		t.Errorf("%d calls to methods the app lacks", n)
	}
}
