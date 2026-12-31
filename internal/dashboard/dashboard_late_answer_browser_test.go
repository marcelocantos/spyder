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
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"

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
	redeemAs(mux)
	dash := dashboard.NewHandler()
	mux.Handle(dashboard.Path, dash)
	mux.Handle(dashboard.Path+"/", dash)
	mux.HandleFunc("/api/v1/", api)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(nestedsandbox.ChromeOptions(),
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

// until waits for the JavaScript expression to turn true, and reports what
// probe says if it never does.
func until(t *testing.T, ctx context.Context, what, js, probe string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !eval[bool](t, ctx, js) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened; page has %q", what, eval[string](t, ctx, probe))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// watchSettled records, in window.settled, each late-answer slot as the page
// finishes with its answer, painted or dropped.
func watchSettled(t *testing.T, ctx context.Context) {
	t.Helper()
	eval[bool](t, ctx, `(() => { const w = whenCurrent; window.settled = [];
		whenCurrent = (slot, ...rest) => w(slot, ...rest).then(v => { settled.push(slot); return v; });
		return true; })()`)
}

// pickApp clicks the named app. The list redraws as it polls, so find and
// click the row in one step.
func pickApp(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	until(t, ctx, "the app "+name,
		`(() => { const a = [...document.querySelectorAll('.app')].find(x => x.querySelector('.name').textContent === '`+name+`'); if (a) a.click(); return !!a; })()`,
		`document.querySelector('#apps').innerText`)
}

func clickTab(t *testing.T, ctx context.Context, tab string) {
	t.Helper()
	if err := chromedp.Do(ctx, chromedp.Click(`.tab[data-tab="`+tab+`"]`)); err != nil {
		t.Fatalf("%s tab: %v", tab, err)
	}
}

func appSession(id, name string, methods ...string) map[string]any {
	return map[string]any{"session_id": id, "app_name": name, "methods": methods}
}

func appList(w http.ResponseWriter, apps ...any) {
	toolReply(w, map[string]any{"listeners": []any{map[string]any{"sessions": apps}}})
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
	var asks atomic.Int32 // requests that carried the credential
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
		asks.Add(1)
		toolReply(w, map[string]any{"idle_after": "30m", "enabled": true})
	})
	t.Cleanup(func() { close(stale.release) })

	if err := chromedp.Do(ctx, chromedp.Navigate(url+"#idle")); err != nil {
		t.Fatalf("open: %v", err)
	}
	await(t, ctx, "the locked request", stale.arrived)

	other, closeOther := chromedp.NewContext(ctx)
	defer closeOther()
	if err := chromedp.Do(other, chromedp.Navigate(url+"#ticket="+cred)); err != nil {
		t.Fatalf("unlock in a second tab: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(`//td[text()="No emulators or simulators running."]`)); err != nil {
		t.Fatalf("first tab after the unlock: %v", err)
	}

	before := asks.Load()
	stale.release <- struct{}{}
	await(t, ctx, "the late refusal", stale.answered)
	// The page acts on the refusal by asking again with the new credential.
	for asks.Load() == before {
		select {
		case <-ctx.Done():
			t.Fatal("the late refusal was never asked again")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if got := eval[string](t, ctx, `localStorage.getItem('spyder-session') || ''`); got != cred {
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
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		var args struct {
			Session string `json:"session_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&args)
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
		case "app_channel_list":
			appList(w,
				appSession("aaaaaaaaaaaaaaaa", "Alpha", "state_query", "screenshot_app"),
				appSession("bbbbbbbbbbbbbbbb", "Bravo", "state_query"),
				appSession("cccccccccccccccc", "Carol", "state_query"),
			)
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

	see := func(sel string) {
		t.Helper()
		if err := chromedp.Do(ctx, chromedp.WaitVisible(sel)); err != nil {
			t.Fatalf("%s: %v", sel, err)
		}
	}

	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	watchSettled(t, ctx)
	pickApp(t, ctx, "Alpha")
	see(`#shot-wrap img`)
	if err := chromedp.Do(ctx, chromedp.Click(`.tab[data-tab="state"]`)); err != nil {
		t.Fatal(err)
	}
	await(t, ctx, "Alpha's catalogue", catalogue.arrived)

	pickApp(t, ctx, "Bravo")
	see(`//div[text()="cars-of-b"]`)
	// Bravo sends no screenshots: nothing of Alpha's stays, nothing to press.
	if got := eval[string](t, ctx, `document.querySelector('#shot-meta').innerText + ' ' + document.querySelector('#shot-auto').disabled + ' ' + document.querySelector('#shot-take').disabled`); got != "— true true" {
		t.Errorf("screen panel for an app without screenshots: %q", got)
	}
	// Bravo's catalogue has settled; Alpha's is the second.
	catalogue.release <- struct{}{}
	until(t, ctx, "the late catalogue being dealt with",
		`settled.filter(s => s === 'slices').length === 2`, `settled.join()`)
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
	pickApp(t, ctx, "Carol")
	see(`//div[text()="cars-of-c"]`)
	slice.release <- struct{}{}
	until(t, ctx, "the late slice being dealt with", `settled.includes('state')`, `settled.join()`)
	if got := eval[string](t, ctx, `document.querySelector('#state-body').innerText`); got != "Pick a slice." {
		t.Errorf("Carol shows Bravo's state: %q", got)
	}
}

// TestDashboard_LogLinesSurviveTabAndAppChanges: reading a log line takes it
// from the app, so a read still outstanding when the owner leaves the tab, or
// picks another app, must still show its lines, ahead of any read after it.
func TestDashboard_LogLinesSurviveTabAndAppChanges(t *testing.T) {
	first, third := newHeld(), newHeld()
	second := make(chan struct{})
	var reads atomic.Int32
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		var args struct {
			Session string `json:"session_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&args)
		line := func(s ...string) {
			lines := []any{}
			for _, l := range s {
				lines = append(lines, map[string]any{"format": l})
			}
			toolReply(w, map[string]any{"lines": lines})
		}
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
		case "app_channel_list":
			appList(w, appSession("aaaaaaaaaaaaaaaa", "Alpha"), appSession("bbbbbbbbbbbbbbbb", "Bravo"))
		case "app_log_get":
			if args.Session[0] != 'a' {
				line()
				return
			}
			switch reads.Add(1) {
			case 1:
				first.wait()
				line("line-one")
			case 2:
				line("line-two")
				close(second)
			case 3:
				third.wait()
				line("line-three")
			default:
				line()
			}
		default:
			toolReply(w, map[string]any{})
		}
	})
	t.Cleanup(func() { close(first.release); close(third.release) })
	const shown = `document.querySelector('#log-body').innerText`
	const inOrder = `(s => s.indexOf('line-one') >= 0 && s.indexOf('line-two') > s.indexOf('line-one'))(` + shown + `)`

	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	pickApp(t, ctx, "Alpha")
	clickTab(t, ctx, "logs")
	await(t, ctx, "the first read", first.arrived)
	clickTab(t, ctx, "tweaks")
	clickTab(t, ctx, "logs")
	// A second read may not start yet. Give the restarted poll one interval
	// (1.5 s) to show that; if one does start, let it land first.
	select {
	case <-second:
		until(t, ctx, "the overtaking read", shown+`.includes('line-two')`, shown)
	case <-time.After(1700 * time.Millisecond):
	}
	first.release <- struct{}{}
	until(t, ctx, "both lines, in order", inOrder, shown)

	await(t, ctx, "the third read", third.arrived)
	pickApp(t, ctx, "Bravo")
	third.release <- struct{}{}
	// The next read of Alpha can only start once the third has been stored.
	pickApp(t, ctx, "Alpha")
	until(t, ctx, "the line read while Bravo was shown", shown+`.includes('line-three')`, shown)
	pickApp(t, ctx, "Bravo")
	until(t, ctx, "Bravo's empty log", shown+` === ''`, shown)
}

// TestDashboard_ThumbnailDoesNotSwallowScreenshot: the owner asks for a
// screenshot, and the sidebar's thumbnail poll gets a newer frame in first.
// The panel must still be answered, and the thumbnail alone must not move it.
func TestDashboard_ThumbnailDoesNotSwallowScreenshot(t *testing.T) {
	asked := newHeld()
	var frame atomic.Value // the image data the next screenshot returns
	var hold atomic.Bool
	const a, b, c = "AAAA", "BBBB", "CCCC"
	frame.Store(a)
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
		case "app_channel_list":
			appList(w, appSession("aaaaaaaaaaaaaaaa", "Alpha", "screenshot_app"))
		case "app_screenshot":
			data := frame.Load().(string)
			if hold.CompareAndSwap(true, false) {
				asked.wait()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "640x480"},
				map[string]any{"type": "image", "mimeType": "image/png", "data": data},
			}})
		default:
			toolReply(w, map[string]any{})
		}
	})
	t.Cleanup(func() { close(asked.release) })
	const panel = `(document.querySelector('#shot-wrap img') || {src: ''}).src`
	const thumb = `(document.querySelector('.app img.thumb') || {src: ''}).src`
	has := func(what, data string) string { return what + `.endsWith(',` + data + `')` }

	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	until(t, ctx, "the first thumbnail", has(thumb, a), thumb)
	eval[bool](t, ctx, `(document.querySelector('#shot-auto').checked = false, true)`)
	pickApp(t, ctx, "Alpha")
	until(t, ctx, "the cached frame in the panel", has(panel, a), panel)

	frame.Store(b)
	hold.Store(true)
	if err := chromedp.Do(ctx, chromedp.Click(`#shot-take`)); err != nil {
		t.Fatal(err)
	}
	await(t, ctx, "the screenshot request", asked.arrived)
	frame.Store(c)
	eval[bool](t, ctx, `(shots['aaaaaaaaaaaaaaaa'].at = 0, refreshApps(), true)`)
	until(t, ctx, "the newer thumbnail", has(thumb, c), thumb)
	if !eval[bool](t, ctx, has(panel, a)) {
		t.Errorf("a thumbnail moved the panel with Auto off: %q", eval[string](t, ctx, panel))
	}
	asked.release <- struct{}{}
	until(t, ctx, "the panel answering the request with the newest frame", has(panel, c), panel)
	if !eval[bool](t, ctx, has(thumb, c)) {
		t.Errorf("the older frame replaced the thumbnail: %q", eval[string](t, ctx, thumb))
	}
}

// TestDashboard_LateResetKeepsUnsavedEdits: a Reset all that answers late
// must not reload, and so wipe, what the owner has since typed, whether in
// another app's tweaks or in this one's.
func TestDashboard_LateResetKeepsUnsavedEdits(t *testing.T) {
	for _, stay := range []bool{false, true} {
		name := map[bool]string{false: "another app", true: "same app again"}[stay]
		t.Run(name, func(t *testing.T) {
			reset := newHeld()
			var done atomic.Bool
			ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
				var args struct {
					Session string `json:"session_id"`
				}
				_ = json.NewDecoder(r.Body).Decode(&args)
				switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
				case "app_channel_list":
					appList(w, appSession("aaaaaaaaaaaaaaaa", "Alpha", "tweak_list"),
						appSession("bbbbbbbbbbbbbbbb", "Bravo", "tweak_list"))
				case "app_tweak_list":
					v := 5
					if done.Load() {
						v = 0
					}
					who := args.Session[:1]
					toolReply(w, []any{
						map[string]any{"name": who + "-speed", "value": v, "default": 0},
						map[string]any{"name": who + "-grip", "value": v, "default": 0},
					})
				case "app_tweak_reset":
					reset.wait()
					done.Store(true)
					toolReply(w, map[string]any{})
				default:
					toolReply(w, map[string]any{})
				}
			})
			t.Cleanup(func() { close(reset.release) })
			value := func(row string) string {
				return `(document.querySelector('#tw-body tr:nth-child(` + row + `) input') || {value: ''}).value`
			}
			typeInto := func(row, text string) {
				t.Helper()
				eval[bool](t, ctx, `(() => { const i = document.querySelector('#tw-body tr:nth-child(`+row+`) input'); i.value = '`+text+`'; i.dispatchEvent(new Event('input')); return true; })()`)
			}
			loaded := func(who string) {
				t.Helper()
				until(t, ctx, who+"'s tweaks", `document.querySelector('#tw-body').innerText.startsWith('`+who+`-speed')`,
					`document.querySelector('#tw-body').innerText`)
			}

			if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
				t.Fatalf("open: %v", err)
			}
			pickApp(t, ctx, "Alpha")
			loaded("a")
			// An edit unsent at the click is one the reset discards.
			typeInto("2", "7")
			if err := chromedp.Do(ctx, chromedp.Click(`#tw-reset-all`)); err != nil {
				t.Fatal(err)
			}
			await(t, ctx, "the reset", reset.arrived)
			pickApp(t, ctx, "Bravo")
			loaded("b")
			if stay {
				pickApp(t, ctx, "Alpha")
				loaded("a")
			}
			typeInto("1", "42")
			reset.release <- struct{}{}
			until(t, ctx, "the reset being reported", `document.querySelector('#toast').textContent === 'reset all'`,
				`document.querySelector('#toast').textContent`)
			if stay {
				until(t, ctx, "the reset values", value("2")+` === '0'`, value("2"))
			}
			if got := eval[string](t, ctx, value("1")); got != "42" {
				t.Errorf("the edit typed during the reset was lost: %q", got)
			}
		})
	}
}

// TestDashboard_OwnerFetchRetriesOnce: two tabs holding different credentials
// can swap the stored one back and forth. A refused call is asked again once,
// and the credential that has not been tried stays stored.
func TestDashboard_OwnerFetchRetriesOnce(t *testing.T) {
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		toolReply(w, map[string]any{})
	})
	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	// Every call is refused and swaps the stored credential; after ten the
	// stand-in gives in, so that an unbounded loop ends and can be counted.
	eval[bool](t, ctx, `(() => {
		const A = 'ab'.repeat(32), B = 'cd'.repeat(32), real = window.fetch;
		localStorage.setItem('spyder-session', A);
		window.sent = [];
		window.fetch = (u, o) => {
			if (u !== '/probe') return real(u, o);
			const cred = o.headers['X-Spyder-Local-Auth'];
			sent.push(cred.slice(0, 2));
			localStorage.setItem('spyder-session', cred === A ? B : A);
			return Promise.resolve(sent.length > 10 ? new Response('{}') :
				new Response('{"error":"owner_credential_required"}', {status: 403}));
		};
		ownerFetch('/probe').then(r => { window.probed = r.status; });
		return true; })()`)
	until(t, ctx, "the call returning", `window.probed !== undefined`, `sent.join()`)
	if got := eval[string](t, ctx, `sent.join() + ' ' + window.probed`); got != "ab,cd 403" {
		t.Errorf("attempts and status: %q", got)
	}
	if got := eval[string](t, ctx, `localStorage.getItem('spyder-session') || ''`); got != strings.Repeat("ab", 32) {
		t.Errorf("the untried credential was dropped (stored %d chars)", len(got))
	}
	if eval[bool](t, ctx, `document.querySelector('#authbar').classList.contains('hidden')`) {
		t.Error("a refused call left the locked bar hidden")
	}
}

// TestDashboard_StoppedStreamStaysStopped: the close of a stream that was
// stopped, or replaced, must not speak for the page.
func TestDashboard_StoppedStreamStaysStopped(t *testing.T) {
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		toolReply(w, map[string]any{})
	})
	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	got := eval[string](t, ctx, `(() => {
		const made = [];
		window.WebSocket = class { constructor() { made.push(this); } close() {} };
		window.VideoDecoder = class { close() {} };
		const box = document.querySelector('#stream-server'), stat = document.querySelector('#stream-stat');
		box.add(new Option('g', 'g')); box.value = 'g';
		connectStream(); connectStream();
		made[1].onopen(); made[0].onclose();
		const replaced = stat.textContent;
		document.querySelector('#stream-stop').click();
		made[1].onclose();
		return replaced + ' / ' + stat.textContent; })()`)
	if got != "watching g / stopped" {
		t.Errorf("status after a replaced and a stopped stream: %q", got)
	}
}

// TestDashboard_RefreshSampleSurvivesPoll: Refresh samples the devices, which
// takes a while; a poll that overtakes it must not leave the sample unshown.
func TestDashboard_RefreshSampleSurvivesPoll(t *testing.T) {
	sample := newHeld()
	var hold, stored atomic.Bool
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		var args struct {
			Sample bool `json:"sample"`
		}
		_ = json.NewDecoder(r.Body).Decode(&args)
		if strings.TrimPrefix(r.URL.Path, "/api/v1/") != "battery_history" {
			toolReply(w, map[string]any{})
			return
		}
		if args.Sample && hold.CompareAndSwap(true, false) {
			sample.wait()
			stored.Store(true)
		}
		samples := []any{}
		if stored.Load() {
			samples = append(samples, map[string]any{"device_id": "d", "ts": "2026-01-01T00:00:00Z", "battery_level": 50})
		}
		toolReply(w, map[string]any{"samples": samples, "latest": samples})
	})
	t.Cleanup(func() { close(sample.release) })
	const stat = `document.querySelector('#batt-stat').textContent`

	if err := chromedp.Do(ctx, chromedp.Navigate(url+"#ticket="+strings.Repeat("ab", 32))); err != nil {
		t.Fatalf("open: %v", err)
	}
	clickTab(t, ctx, "battery")
	until(t, ctx, "the empty chart", stat+`.startsWith('No samples')`, stat)
	watchSettled(t, ctx)
	hold.Store(true)
	if err := chromedp.Do(ctx, chromedp.Click(`#batt-refresh`)); err != nil {
		t.Fatal(err)
	}
	await(t, ctx, "the sample", sample.arrived)
	eval[bool](t, ctx, `(loadBattery(false), true)`)
	until(t, ctx, "the overtaking poll", `settled.includes('battery')`, stat)
	sample.release <- struct{}{}
	until(t, ctx, "the sample showing", stat+`.startsWith('1 device')`, stat)
}
