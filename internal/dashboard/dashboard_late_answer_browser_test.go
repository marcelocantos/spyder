// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/marcelocantos/spyder/internal/dashboard"
)

// held keeps a reply back until the test lets it go, so an answer can be
// made to arrive after the page has moved on.
type held struct {
	arrived, release, answered chan struct{}
	once, done                 sync.Once
}

func newHeld() *held {
	return &held{arrived: make(chan struct{}), release: make(chan struct{}), answered: make(chan struct{})}
}

func (h *held) wait() {
	h.once.Do(func() { close(h.arrived) })
	<-h.release
}

func (h *held) sent() { h.done.Do(func() { close(h.answered) }) }

// dashboardTab serves the dashboard over api and opens a browser on it.
func dashboardTab(t *testing.T, api http.HandlerFunc) (context.Context, string) {
	t.Helper()
	chromePath := findChrome(t)
	mux := http.NewServeMux()
	dash := dashboard.NewHandler()
	mux.Handle(dashboard.Path, dash)
	mux.Handle(dashboard.Path+"/", dash)
	mux.HandleFunc("/api/v1/", api)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(chromedp.DefaultExecAllocatorOptions[:],
			chromedp.ExecPath(chromePath),
			chromedp.Flag("headless", true),
			chromedp.Flag("disable-gpu", true),
		)...)
	t.Cleanup(cancelAlloc)
	browser, cancelBrowser := chromedp.NewContext(allocCtx)
	t.Cleanup(cancelBrowser)
	if err := chromedp.Do(browser); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	ctx, cancel := context.WithTimeout(browser, 60*time.Second)
	t.Cleanup(cancel)
	return ctx, srv.URL + dashboard.Path
}

func toolReply(w http.ResponseWriter, v any) {
	text, _ := json.Marshal(v)
	_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}})
}

func await(t *testing.T, ctx context.Context, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", what, ctx.Err())
	}
}

func eval[T any](t *testing.T, ctx context.Context, js string) T {
	t.Helper()
	v, err := chromedp.Run(ctx, chromedp.Evaluate[T](js))
	if err != nil {
		t.Fatalf("%s: %v", js, err)
	}
	return v
}

// TestDashboard_LateRefusalKeepsNewCredential: a request made while the tab
// was locked is refused only after another tab has unlocked. The refusal is
// about the old state: it must not drop the new credential or bring the bar
// back, and the panel that asked gets its answer.
func TestDashboard_LateRefusalKeepsNewCredential(t *testing.T) {
	cred := strings.Repeat("ab", 32)
	stale := newHeld()
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.URL.Path, "/api/v1/") != "idle_halt" {
			toolReply(w, map[string]any{})
			return
		}
		if r.Header.Get("X-Spyder-Local-Auth") != cred {
			stale.wait()
			defer stale.sent()
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"owner_credential_required"}`))
			return
		}
		toolReply(w, map[string]any{"idle_after": "30m", "enabled": true})
	})
	t.Cleanup(func() { close(stale.release) })

	if err := chromedp.Do(ctx, chromedp.Navigate(url+"#idle")); err != nil {
		t.Fatalf("open: %v", err)
	}
	await(t, ctx, "the locked request", stale.arrived)

	other, closeOther := chromedp.NewContext(ctx)
	defer closeOther()
	if err := chromedp.Do(other, chromedp.Navigate(url+"#auth="+cred)); err != nil {
		t.Fatalf("unlock in a second tab: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(`//td[text()="No emulators or simulators running."]`)); err != nil {
		t.Fatalf("first tab after the unlock: %v", err)
	}

	stale.release <- struct{}{}
	await(t, ctx, "the late refusal", stale.answered)
	time.Sleep(500 * time.Millisecond) // for the page to act on it
	if got := eval[string](t, ctx, `localStorage.getItem('spyder-local-auth') || ''`); got != cred {
		t.Errorf("a late refusal dropped the new credential (stored: %d chars)", len(got))
	}
	if !eval[bool](t, ctx, `document.querySelector('#authbar').classList.contains('hidden')`) {
		t.Error("a late refusal brought the locked bar back")
	}
	if got := eval[string](t, ctx, `document.querySelector('#idle-stat').innerText`); got != "limit 30m" {
		t.Errorf("idle tab says %q", got)
	}
}

// TestDashboard_LateAnswerForAnotherApp: the owner switches apps while the
// first app's state catalogue, and then a slice of it, are still on the way.
// Neither may touch what the second app shows.
func TestDashboard_LateAnswerForAnotherApp(t *testing.T) {
	catalogue, slice := newHeld(), newHeld()
	app := func(id, name string, methods ...string) map[string]any {
		return map[string]any{"session_id": id, "app_name": name, "methods": methods}
	}
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		var args struct {
			Session string `json:"session_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&args)
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
		case "app_channel_list":
			toolReply(w, map[string]any{"listeners": []any{map[string]any{"sessions": []any{
				app("aaaaaaaaaaaaaaaa", "Alpha", "state_query", "screenshot_app"),
				app("bbbbbbbbbbbbbbbb", "Bravo", "state_query"),
				app("cccccccccccccccc", "Carol", "state_query"),
			}}}})
		case "app_screenshot":
			_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "640x480"},
				map[string]any{"type": "image", "mimeType": "image/png", "data": "iVBORw0KGgo="},
			}})
		case "app_state_slices":
			if args.Session[0] == 'a' {
				catalogue.wait()
				defer catalogue.sent()
				toolReply(w, map[string]any{"slices": []any{}})
				return
			}
			toolReply(w, map[string]any{"slices": []any{"cars-of-" + args.Session[:1]}})
		case "app_state":
			slice.wait()
			defer slice.sent()
			toolReply(w, map[string]any{"owner": args.Session[:1]})
		default:
			toolReply(w, map[string]any{})
		}
	})
	t.Cleanup(func() { close(catalogue.release); close(slice.release) })

	// The list redraws as it polls, so find and click the row in one step.
	pick := func(name string) {
		t.Helper()
		js := `(() => { const a = [...document.querySelectorAll('.app')].find(x => x.querySelector('.name').textContent === '` + name + `'); if (a) a.click(); return !!a; })()`
		for !eval[bool](t, ctx, js) {
			time.Sleep(50 * time.Millisecond)
		}
	}
	see := func(sel string) {
		t.Helper()
		if err := chromedp.Do(ctx, chromedp.WaitVisible(sel)); err != nil {
			t.Fatalf("%s: %v", sel, err)
		}
	}

	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	pick("Alpha")
	see(`#shot-wrap img`)
	if err := chromedp.Do(ctx, chromedp.Click(`.tab[data-tab="state"]`)); err != nil {
		t.Fatal(err)
	}
	await(t, ctx, "Alpha's catalogue", catalogue.arrived)

	pick("Bravo")
	see(`//div[text()="cars-of-b"]`)
	// Bravo sends no screenshots: nothing of Alpha's stays, nothing to press.
	if got := eval[string](t, ctx, `document.querySelector('#shot-meta').innerText + ' ' + document.querySelector('#shot-auto').disabled + ' ' + document.querySelector('#shot-take').disabled`); got != "— true true" {
		t.Errorf("screen panel for an app without screenshots: %q", got)
	}
	catalogue.release <- struct{}{}
	await(t, ctx, "the late catalogue", catalogue.answered)
	time.Sleep(500 * time.Millisecond) // for the page to act on it
	if got := eval[string](t, ctx, `document.querySelector('#state-slices').innerText`); got != "cars-of-b" {
		t.Errorf("Bravo's slices replaced by Alpha's late answer: %q", got)
	}
	if eval[bool](t, ctx, `document.querySelector('#state-refresh').classList.contains('hidden')`) {
		t.Error("Alpha's late answer hid Bravo's Refresh")
	}

	if err := chromedp.Do(ctx, chromedp.Click(`//div[text()="cars-of-b"]`)); err != nil {
		t.Fatal(err)
	}
	await(t, ctx, "Bravo's slice", slice.arrived)
	pick("Carol")
	see(`//div[text()="cars-of-c"]`)
	slice.release <- struct{}{}
	await(t, ctx, "the late slice", slice.answered)
	time.Sleep(500 * time.Millisecond)
	if got := eval[string](t, ctx, `document.querySelector('#state-body').innerText`); got != "Pick a slice." {
		t.Errorf("Carol shows Bravo's state: %q", got)
	}
}
