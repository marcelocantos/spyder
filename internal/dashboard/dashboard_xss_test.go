// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"

	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/rest"
)

// pageAndScript is the dashboard page followed by its script, for the
// tests that look for markup and code in either.
func pageAndScript(t *testing.T, base string) []byte {
	t.Helper()
	return append(httpGet(t, base+"/"), httpGet(t, base+dashboard.ScriptPath)...)
}

// Every response of the dashboard carries the Content-Security-Policy:
// script only from the daemon's own file, no framing.
func TestDashboardSendsAContentSecurityPolicy(t *testing.T) {
	srv := httptest.NewServer(dashboard.NewHandler())
	t.Cleanup(srv.Close)
	for _, path := range []string{"/", dashboard.Path, dashboard.ScriptPath, dashboard.Path + "/anything"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		csp := resp.Header.Get("Content-Security-Policy")
		for _, want := range []string{"script-src 'self'", "frame-ancestors 'none'", "default-src 'none'", "base-uri 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s: policy %q lacks %q", path, csp, want)
			}
		}
		scriptSrc := regexp.MustCompile(`script-src[^;]*`).FindString(csp)
		if strings.Contains(scriptSrc, "unsafe-inline") || strings.Contains(scriptSrc, "unsafe-eval") {
			t.Errorf("%s: script-src allows inline script or eval: %s", path, scriptSrc)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: no nosniff", path)
		}
	}
	resp, _ := http.Get(srv.URL + dashboard.ScriptPath)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("script served as %q", ct)
	}
}

// The page has no inline script and no inline event handler, and the
// script writes markup only through setHTML, which escapes. A new sink
// fails here before it can ship.
func TestDashboardHasNoUnescapedHTMLSink(t *testing.T) {
	srv := httptest.NewServer(dashboard.NewHandler())
	t.Cleanup(srv.Close)
	page := string(httpGet(t, srv.URL+"/"))
	script := string(httpGet(t, srv.URL+dashboard.ScriptPath))

	for _, m := range regexp.MustCompile(`(?is)<script[^>]*>`).FindAllString(page, -1) {
		if !strings.Contains(m, "src=") {
			t.Errorf("inline script in the page: %s", m)
		}
	}
	if regexp.MustCompile(`(?is)\son[a-z]+\s*=\s*["']`).MatchString(page) {
		t.Error("inline event handler attribute in the page")
	}
	if strings.Contains(page, "javascript:") || strings.Contains(script, "javascript:") {
		t.Error("a javascript: URL")
	}
	if n := strings.Count(script, ".innerHTML"); n != 1 {
		t.Errorf("%d uses of .innerHTML in the script, want exactly the one inside setHTML", n)
	}
	for _, banned := range []string{"insertAdjacentHTML", "outerHTML", "document.write", "eval(", "new Function", "createContextualFragment", "srcdoc", "DOMParser"} {
		if strings.Contains(script, banned) {
			t.Errorf("the script uses %s", banned)
		}
	}
	// A string that carries an event handler into markup.
	if regexp.MustCompile("(?is)html`[^`]*\\son[a-z]+\\s*=").MatchString(script) {
		t.Error("an html template carries an inline event handler")
	}
}

// What an app, a device or a run says reaches the page as text. This is
// the real browser: a tweak's default, its name, the app's name and the
// session id carry markup that would run if it were written as HTML.
func TestDashboardShowsAppControlledTextAsText(t *testing.T) {
	chromePath := findChrome(t)
	const payload = `<img src="x" onerror="window.__pwned=1">`
	toolResult := func(v any) map[string]any {
		b, _ := json.Marshal(v)
		return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}}
	}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		var out any
		switch strings.TrimPrefix(r.URL.Path, rest.Prefix) {
		case "app_channel_list":
			out = toolResult(map[string]any{"listeners": []map[string]any{{"sessions": []map[string]any{{
				"session_id": payload + "0123456789", "app_name": payload, "methods": []string{"tweak_list"}}}}}})
		case "app_tweak_list":
			out = toolResult([]map[string]any{{"name": payload, "value": payload, "default": map[string]any{"k": payload}},
				{"name": "plain", "value": 1, "default": payload}})
		default:
			out = map[string]any{"content": []map[string]any{{"type": "text", "text": "unavailable"}}, "isError": true}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux := http.NewServeMux()
	mux.Handle(rest.Prefix, api)
	dash := dashboard.NewHandler()
	mux.Handle(dashboard.Path, dash)
	mux.Handle(dashboard.Path+"/", dash)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(nestedsandbox.ChromeOptions(),
			chromedp.ExecPath(chromePath), chromedp.Flag("headless", true), chromedp.Flag("disable-gpu", true))...)
	defer cancelAlloc()
	browser, cancelBrowser := chromedp.NewContext(allocCtx)
	defer cancelBrowser()
	if err := chromedp.Do(browser); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	ctx, cancel := context.WithTimeout(browser, 60*time.Second)
	defer cancel()
	if err := chromedp.Do(ctx,
		chromedp.Navigate(srv.URL+dashboard.Path),
		chromedp.WaitVisible(`#apps .app`),
		chromedp.Click(`#apps .app`),
		chromedp.WaitVisible(`#tw-body .def`),
	); err != nil {
		t.Fatalf("open the tweaks: %v", err)
	}
	probe := func(js string) string {
		t.Helper()
		out, err := chromedp.Run(ctx, chromedp.Evaluate[string](js))
		if err != nil {
			t.Fatalf("%s: %v", js, err)
		}
		return out
	}
	if got := probe(`document.querySelectorAll("#apps img[src='x'], #tw-body img").length + ""`); got != "0" {
		t.Errorf("%s image elements came out of app-controlled text: it was written as HTML", got)
	}
	if got := probe(`String(window.__pwned)`); got != "undefined" {
		t.Errorf("app-controlled text ran as script: __pwned = %s", got)
	}
	defs := probe(`Array.from(document.querySelectorAll("#tw-body .def")).map(e => e.textContent).join("|")`)
	if !strings.Contains(defs, payload) {
		t.Errorf("the default column does not show the app's text as text: %q", defs)
	}
	if got := probe(`document.querySelector("#apps .name").textContent`); got != payload {
		t.Errorf("app name shown as %q, want the literal text", got)
	}
	// The policy itself: a script the page did not load from its own file
	// does not run, whatever put it there.
	probe(`(() => { const s = document.createElement("script"); s.textContent = "window.__inline = 1"; document.body.appendChild(s); return ""; })()`)
	if got := probe(`String(window.__inline)`); got != "undefined" {
		t.Errorf("an inline script ran in spite of the Content-Security-Policy: %s", got)
	}
}
