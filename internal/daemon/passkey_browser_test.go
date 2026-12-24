// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/webauthn"
	"github.com/chromedp/chromedp"

	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/paths"
)

// TestDashboard_PasskeyUnlock is the real-browser oracle for unlocking the
// dashboard, through the daemon's own handler with the owner gate on and
// Chrome's virtual platform authenticator standing in for the finger: a
// locked tab gives the Terminal command; the page `spyder dashboard` opens
// swaps its code for a session and sets up a key; one button then unlocks
// the browser; without user verification it does not; and a removed key, or
// a browser without one, gets the command. SPYDER_SHOT_DIR receives
// screenshots.
func TestDashboard_PasskeyUnlock(t *testing.T) {
	chromePath := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	if _, err := os.Stat(chromePath); err != nil {
		p, err := exec.LookPath("chromium")
		if err != nil {
			t.Skip("no Chrome")
		}
		chromePath = p
	}
	t.Setenv("SPYDER_OWNER_GATE", "")
	t.Setenv(paths.DataDirEnv, t.TempDir())
	rh, cred := buildRoutes(t)
	srv := httptest.NewServer(rh)
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	rh.passkeys.Enable(port)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(chromedp.DefaultExecAllocatorOptions[:],
			chromedp.ExecPath(chromePath),
			chromedp.Flag("headless", true),
			chromedp.Flag("disable-gpu", true),
			chromedp.WindowSize(1200, 500),
		)...)
	defer cancelAlloc()
	browser, cancelBrowser := chromedp.NewContext(allocCtx)
	defer cancelBrowser()
	if err := chromedp.Do(browser); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	ctx, cancel := context.WithTimeout(browser, 60*time.Second)
	defer cancel()

	added, err := chromedp.Run(ctx, chromedp.Action[webauthn.AddVirtualAuthenticatorResult](
		func(ctx context.Context, target *chromedp.Target) (webauthn.AddVirtualAuthenticatorResult, error) {
			var none webauthn.AddVirtualAuthenticatorResult
			if _, err := cdp.Call(ctx, target, webauthn.Enable, webauthn.EnableParams{}); err != nil {
				return none, err
			}
			return cdp.Call(ctx, target, webauthn.AddVirtualAuthenticator, webauthn.AddVirtualAuthenticatorParams{
				Options: &webauthn.VirtualAuthenticatorOptions{
					Protocol: webauthn.AuthenticatorProtocolCtap2, Transport: webauthn.AuthenticatorTransportInternal,
					HasResidentKey: true, HasUserVerification: true, IsUserVerified: true,
					AutomaticPresenceSimulation: true,
				}})
		}))
	if err != nil {
		t.Fatalf("virtual authenticator: %v", err)
	}
	eval := func(js string) string {
		v, err := chromedp.Run(ctx, chromedp.Evaluate[string](js))
		if err != nil {
			t.Fatalf("%s: %v", js, err)
		}
		return v
	}
	wait := func(what, js string) {
		for i := 0; i < 100; i++ {
			if eval(`String(!!(`+js+`))`) == "true" {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; page says:\n%s", what, eval(`location.href + "\n" + document.body.innerText`))
	}
	shown := func(id string) string {
		return `document.querySelector('#` + id + `').offsetParent !== null`
	}
	open := func(url string) {
		if err := chromedp.Do(ctx, chromedp.Navigate("about:blank"), chromedp.Navigate(url)); err != nil {
			t.Fatalf("open: %v", err)
		}
	}
	shot := func(name string) {
		dir := os.Getenv("SPYDER_SHOT_DIR")
		if dir == "" {
			return
		}
		png, err := chromedp.Run(ctx, chromedp.CaptureScreenshot())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".png"), png, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	base := srv.URL + dashboard.Path // http://127.0.0.1:port/dashboard
	local := "http://localhost:" + port + dashboard.Path
	const session = `localStorage.getItem('spyder-session')`
	const unlockedBar = `document.querySelector('#authbar').classList.contains('hidden')`
	// ticket is what `spyder dashboard` does before it opens the browser.
	ticket := func() string {
		nonce, err := localauth.NewSecret()
		if err != nil {
			t.Fatal(err)
		}
		if err := localauth.WritePrivate(localauth.EnrolPath(), []byte(nonce)); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/auth/ticket", strings.NewReader(`{"enrol":"`+nonce+`"}`))
		req.Header.Set(localauth.Header, cred)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Ticket string }
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Ticket == "" {
			t.Fatalf("ticket: %s %v", resp.Status, err)
		}
		return out.Ticket
	}

	// An old address, with the credential an older version put in it and in
	// this origin's storage: the page moves to localhost with neither.
	open(srv.URL + dashboard.Path + "/app.js") // this origin, without the page
	eval(`localStorage.setItem('spyder-local-auth', 'old'), ''`)
	open(base + "#idle&auth=" + cred)
	wait("the locked bar", shown("auth-terminal"))
	if href := eval(`location.href`); href != local+"#idle" {
		t.Errorf("page is at %s, want %s", href, local+"#idle")
	}
	if eval(`String(`+session+`)`) != "null" || eval(`String(`+shown("auth-passkey")+`)`) != "false" {
		t.Error("an old address unlocked the page, or a button shows with no key")
	}
	shot("locked-no-key")
	open(srv.URL + dashboard.Path + "/app.js")
	if got := eval(`String(localStorage.getItem('spyder-local-auth'))`); got != "null" {
		t.Error("the old origin still holds the credential")
	}

	// As `spyder dashboard` opens it.
	code := ticket()
	open(local + "#idle&ticket=" + code)
	wait("the set-up offer", shown("auth-setup")+` && `+unlockedBar)
	wait("the idle tab's answer", `!/Locked|loading/i.test(document.querySelector('#idle-stat').innerText)`)
	if href := eval(`location.href`); href != local+"#idle" {
		t.Errorf("page is at %s: the code stays in the address", href)
	}
	first := eval(session)
	if first == cred || first == code || len(first) != len(cred) {
		t.Error("the page holds something other than a session of its own")
	}
	shot("offer")
	eval(`document.querySelector('#auth-setup').click(), ''`)
	wait("the key to register", `!(`+shown("auth-setup")+`) && localStorage.getItem('spyder-passkey')`)
	eval(`document.querySelector('#keys-open').click(), ''`)
	wait("the key in the list", `document.querySelectorAll('.keyrow').length === 1 && /this browser/.test(document.querySelector('.keyrow').innerText)`)
	shot("keys")

	// The code again, from the browser's history: nothing, and it says so.
	eval(`localStorage.removeItem('spyder-session'), ''`)
	open(local + "#idle&ticket=" + code)
	wait("the used code to be refused", shown("auth-msg")+` && /used already/.test(document.querySelector('#auth-msg').innerText)`)

	// Locked, with a key: one button, and the command still there.
	open(local + "#idle")
	wait("the unlock button", shown("auth-unlock"))
	if eval(`String(`+shown("auth-terminal")+`)`) != "true" {
		t.Error("the Terminal command is gone")
	}
	shot("locked")
	eval(`document.querySelector('#auth-unlock').click(), ''`)
	wait("the unlock", session+` && `+unlockedBar)
	if got := eval(session); got == cred || got == first {
		t.Error("unlock stored something other than a new session")
	}
	if eval(`String(`+shown("auth-setup")+`)`) != "false" {
		t.Error("a browser with a key is offered another")
	}
	shot("unlocked")

	refused := func(token string) bool {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/stream/stats", nil)
		req.Header.Set(localauth.Header, token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusForbidden
	}
	// Lock ends the session, at the daemon and in every tab of this browser,
	// and leaves the passkey to unlock with again.
	second, cancelSecond := chromedp.NewContext(ctx)
	defer cancelSecond()
	if err := chromedp.Do(second, chromedp.Navigate(local+"#idle")); err != nil {
		t.Fatal(err)
	}
	const lockedTab = `!document.querySelector('#authbar').classList.contains('hidden') && !localStorage.getItem('spyder-session') && !document.querySelector('#auth-passkey').classList.contains('hidden') && document.querySelector('#lock').offsetParent === null`
	// settles waits through the reload, when a page has nothing to answer.
	settles := func(tab context.Context, what, js string) {
		for i := 0; i < 100; i++ {
			v, err := chromedp.Run(tab, chromedp.Evaluate[string](`String(!!(`+js+`))`))
			if err == nil && v == "true" {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	settles(second, "the second tab unlocked", `document.querySelector('#lock').offsetParent !== null`)
	held := eval(session)
	eval(`document.querySelector('#lock').click(), ''`)
	settles(ctx, "the locked tab", lockedTab)
	settles(second, "the second tab to lock too", lockedTab)
	if !refused(held) {
		t.Error("a locked session still works")
	}
	shot("relocked")
	cancelSecond()

	// Running `spyder dashboard` again replaces the browser's session, and
	// ends the one it replaces.
	open(local + "#idle&ticket=" + ticket())
	wait("a session", session)
	replaced := eval(session)
	open(local + "#idle&ticket=" + ticket())
	wait("the next session", session+` && `+session+` !== '`+replaced+`'`)
	for i := 0; !refused(replaced); i++ {
		if i == 50 {
			t.Fatal("the replaced session still works")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if refused(eval(session)) {
		t.Error("the new session was ended")
	}

	// A finger that is not the owner's gets nothing.
	verified := func(is bool) {
		if _, err := chromedp.Run(ctx, chromedp.Action[cdp.Empty](
			func(ctx context.Context, target *chromedp.Target) (cdp.Empty, error) {
				return cdp.Call(ctx, target, webauthn.SetUserVerified,
					webauthn.SetUserVerifiedParams{AuthenticatorID: added.AuthenticatorID, IsUserVerified: is})
			})); err != nil {
			t.Fatal(err)
		}
	}
	verified(false)
	eval(`localStorage.removeItem('spyder-session'), ''`)
	open(local + "#idle")
	wait("the unlock button", shown("auth-unlock"))
	eval(`document.querySelector('#auth-unlock').click(), ''`)
	wait("the failure to be said", shown("auth-msg")+` && `+shown("auth-terminal"))
	if eval(`String(`+session+`)`) != "null" {
		t.Error("an unverified user got a session")
	}
	shot("failed")
	verified(true)

	// A second browser: the daemon has a key, this one does not. It gets the
	// command, and an offer of its own once unlocked.
	key := eval(`localStorage.getItem('spyder-passkey')`)
	eval(`localStorage.clear(), ''`)
	open(local + "#idle")
	wait("the locked bar", shown("auth-terminal"))
	time.Sleep(300 * time.Millisecond) // for a button that should not come
	if eval(`String(`+shown("auth-unlock")+`)`) != "false" {
		t.Error("a browser without a key shows the unlock button")
	}
	open(local + "#idle&ticket=" + ticket())
	wait("the second browser's own offer", shown("auth-setup"))

	// Removing the key from here locks the first browser out.
	eval(`document.querySelector('#keys-open').click(), ''`)
	wait("the key in the list", `document.querySelector('.keyrow button')`)
	eval(`document.querySelector('.keyrow button').click(), ''`)
	wait("the key to go", `/No passkeys/.test(document.querySelector('#keys-list').innerText)`)
	eval(`localStorage.clear(), localStorage.setItem('spyder-passkey', '` + key + `'), ''`)
	open(local + "#idle")
	wait("the locked bar", shown("auth-terminal"))
	time.Sleep(300 * time.Millisecond)
	if eval(`String(`+shown("auth-unlock")+`)`) != "false" {
		t.Error("a removed key still has a button")
	}

	// Where passkeys cannot work, the page says why.
	rh.passkeys.Disable("the daemon listens on every network address (:3030)")
	open(srv.URL + dashboard.Path + "#idle")
	wait("the reason", shown("auth-off")+` && /Passkeys are off: the daemon listens on every/.test(document.querySelector('#auth-off').innerText)`)
	shot("off")
	open(srv.URL + dashboard.Path + "#idle&ticket=" + func() string {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/auth/ticket", strings.NewReader(`{}`))
		req.Header.Set(localauth.Header, cred)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Ticket string }
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.Ticket
	}())
	wait("the code to work without passkeys", session+` && `+unlockedBar)
}
