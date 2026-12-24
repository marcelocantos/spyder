// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"net"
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
	"github.com/marcelocantos/spyder/internal/paths"
)

// TestDashboard_PasskeyUnlock is the real-browser oracle for Touch ID
// unlock, through the daemon's own handler with the owner gate on and
// Chrome's virtual platform authenticator standing in for the finger: a
// locked tab gives the Terminal command; an unlocked one registers a key;
// after the credential is gone, one button brings it back; and without
// user verification it does not. SPYDER_SHOT_DIR receives screenshots.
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

	// Locked, no key yet: the command. The IP address moves to localhost.
	open(base + "#idle")
	wait("the locked bar", shown("auth-terminal"))
	if href := eval(`location.href`); !strings.HasPrefix(href, "http://localhost:"+port) {
		t.Errorf("page is at %s, want localhost", href)
	}

	// Unlocked as `spyder dashboard` leaves it: offers Touch ID.
	open(base + "#idle&auth=" + cred)
	wait("the set-up offer", shown("auth-setup"))
	shot("passkey-offer")
	eval(`document.querySelector('#auth-setup').click(), ''`)
	wait("the key to register", `!(`+shown("auth-setup")+`)`)

	// The credential gone: one button, no command.
	eval(`localStorage.clear(), ''`)
	open("http://localhost:" + port + dashboard.Path + "#idle")
	wait("the Touch ID button", shown("auth-unlock"))
	if eval(`String(`+shown("auth-terminal")+`)`) != "false" {
		t.Error("the command shows beside the Touch ID button")
	}
	shot("passkey-locked")
	eval(`document.querySelector('#auth-unlock').click(), ''`)
	wait("the unlock", `localStorage.getItem('spyder-local-auth') && document.querySelector('#authbar').classList.contains('hidden')`)
	if got := eval(`localStorage.getItem('spyder-local-auth')`); got != cred {
		t.Error("unlock stored something other than the credential")
	}
	shot("passkey-unlocked")

	// A finger that is not the owner's gets nothing.
	if _, err := chromedp.Run(ctx, chromedp.Action[cdp.Empty](
		func(ctx context.Context, target *chromedp.Target) (cdp.Empty, error) {
			return cdp.Call(ctx, target, webauthn.SetUserVerified,
				webauthn.SetUserVerifiedParams{AuthenticatorID: added.AuthenticatorID, IsUserVerified: false})
		})); err != nil {
		t.Fatal(err)
	}
	eval(`localStorage.clear(), ''`)
	open("http://localhost:" + port + dashboard.Path + "#idle")
	wait("the Touch ID button", shown("auth-unlock"))
	eval(`document.querySelector('#auth-unlock').click(), ''`)
	wait("the failure to be said, with the command as the way through", shown("auth-msg")+` && `+shown("auth-terminal"))
	if eval(`String(localStorage.getItem('spyder-local-auth'))`) != "null" {
		t.Error("an unverified user got the credential")
	}
	shot("passkey-failed")
}
