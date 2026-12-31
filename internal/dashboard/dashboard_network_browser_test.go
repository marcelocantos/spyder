// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"

	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/lanprobe"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/rest"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// listOnlyAdapter lists fixed devices; nothing else is called on it here.
type listOnlyAdapter struct {
	device.Adapter
	devices []device.Info
}

func (a listOnlyAdapter) List() ([]device.Info, error) { return a.devices, nil }

var netBeaconCmd = regexp.MustCompile(`echo (spyder-lan [0-9a-f]+);.*nc -u \S+ (\d+)`)

// netBounce is the phone's side of the Reconnect button's Wi-Fi toggle.
var netBounce lanprobe.BounceFake

// netFakeAdb answers the LAN probe's adb commands for one healthy device
// whose beacon always arrives (over loopback).
func netFakeAdb(_ context.Context, args ...string) ([]byte, error) {
	cmd := args[len(args)-1]
	if out, ok := netBounce.Launch(cmd); ok {
		return out, nil
	}
	switch {
	case len(args) > 2 && args[2] == "logcat":
		return []byte("  1796400001.200  1 1 I SpyderPlayer: [x] pigeon: session up; catalog stream open; path relay: LAN dial 192.168.1.217:61425 failed: send failed\n"), nil
	case strings.Contains(cmd, "cmd wifi status"):
		return []byte(netBounce.Journal(cmd) + `WifiInfo: SSID: "ORBI95", BSSID: 28:94:01:38:74:7e, IP: /192.168.1.185, Supplicant state: COMPLETED, RSSI: -49, Frequency: 5180MHz`), nil
	case strings.Contains(cmd, "nc -u"):
		m := netBeaconCmd.FindStringSubmatch(cmd)
		c, err := net.Dial("udp4", "127.0.0.1:"+m[2])
		if err != nil {
			return nil, err
		}
		defer c.Close()
		_, _ = c.Write([]byte(m[1] + "\n"))
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected adb %v", args)
}

// TestDashboard_NetworkTabInRealBrowser is the real-browser oracle for
// the Network tab (🎯T260): a device in the one_way state shows as such
// with its BSSID and player sessions, the tab fits a phone without
// horizontal page scroll, and Reconnect runs wifi_reconnect and shows
// the recovered state.
func TestDashboard_NetworkTabInRealBrowser(t *testing.T) {
	chromePath := findChrome(t)
	dir := t.TempDir()
	testhome.Data(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "inventory.json"),
		[]byte(`[{"alias":"Tab A9","platform":"android","android_serial":"R8YY104M39Z"}]`), 0o600); err != nil {
		t.Fatal(err)
	}

	android := listOnlyAdapter{devices: []device.Info{{UUID: "R8YY104M39Z", Platform: "android", Model: "SM-X110"}}}
	h := spydermcp.NewHandlerWithAdapters(listOnlyAdapter{}, android)
	b, err := lanprobe.ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	var pingOK atomic.Bool
	h.SetLANProberForTest(&lanprobe.Prober{
		Adb:       netFakeAdb,
		Beacon:    b,
		Ping:      func(context.Context, string) bool { return pingOK.Load() },
		HostIPFor: func(net.IP) (net.IP, bool) { return net.ParseIP("192.168.1.217").To4(), true },
	})

	mux := http.NewServeMux()
	mux.Handle(rest.Prefix, rest.NewHandler(h))
	dash := dashboard.NewHandler()
	mux.Handle(dashboard.Path, dash)
	mux.Handle(dashboard.Path+"/", dash)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Two probes with the Mac's ping lost settle the device in one_way.
	postTool(t, srv.URL, "lan_check", nil)
	postTool(t, srv.URL, "lan_check", nil)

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

	row := `#net-body tr[data-device="R8YY104M39Z"]`
	for _, vp := range []struct {
		name          string
		width, height int64
	}{
		{"desktop", 1440, 900},
		{"phone", 375, 812},
	} {
		// The first context to run starts the browser; cancelling it would
		// close the browser, so every cancel waits for the test's end.
		ctx, cancel := context.WithTimeout(browser, 45*time.Second)
		defer cancel()
		if err := chromedp.Do(ctx,
			chromedp.EmulateViewport(vp.width, vp.height),
			// A distinct URL per viewport forces a real load at that size:
			// navigating to the same URL with only a fragment does not.
			chromedp.Navigate(srv.URL+dashboard.Path+"?vp="+vp.name+"#network"),
			chromedp.WaitVisible(row),
		); err != nil {
			t.Fatalf("%s: open network tab: %v", vp.name, err)
		}
		// SPYDER_DASHBOARD_SHOTS=<dir> saves each viewport's render for a
		// person to look at.
		if dir := os.Getenv("SPYDER_DASHBOARD_SHOTS"); dir != "" {
			if png, err := chromedp.Run(ctx, chromedp.FullScreenshot(100)); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "network-"+vp.name+".png"), png, 0o644)
			}
		}
		text, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('`+row+`').innerText + "\n" +
  (document.querySelector('#net-body tr[data-detail-for="R8YY104M39Z"]') || {innerText: ""}).innerText`))
		if err != nil {
			t.Fatalf("%s: row text: %v", vp.name, err)
		}
		for _, want := range []string{"Tab A9", "one way", "lost", "28:94:01:38:74:7e", "ORBI95", "5GHz", "0 LAN / 1 relay (1 LAN dial failed)", "Reconnect", "wifi_reconnect"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: row missing %q: %q", vp.name, want, text)
			}
		}
		overflow, err := chromedp.Run(ctx, chromedp.Evaluate[int](`(() => {
  const root = document.documentElement;
  let worst = Math.max(0, root.scrollWidth - root.clientWidth);
  for (const el of document.querySelectorAll("#tab-network, .main, .content")) {
    const o = el.scrollWidth - el.clientWidth;
    if (o > worst) worst = o;
  }
  return worst;
})()`))
		if err != nil {
			t.Fatalf("%s: overflow measure: %v", vp.name, err)
		}
		if overflow > 0 {
			culprits, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`[...document.querySelectorAll("body *")]
  .filter(el => !el.closest(".net-wrap, .tabs") && el.getBoundingClientRect().right > document.documentElement.clientWidth + 1)
  .slice(0, 8).map(el => el.tagName + (el.id ? "#" + el.id : "") + "." + el.className + " right=" + Math.round(el.getBoundingClientRect().right)).join("; ")`))
			t.Errorf("%s: horizontal page overflow %dpx in the network tab (the table must scroll inside .net-wrap); beyond the viewport: %s", vp.name, overflow, culprits)
		}
		// The selected tab is in view even when the tab strip scrolls.
		inView, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
  const r = document.querySelector('.tab[data-tab="network"]').getBoundingClientRect();
  return r.left >= 0 && r.right <= document.documentElement.clientWidth;
})()`))
		if err != nil || !inView {
			dbg, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`(() => { const s = document.querySelector('.tabs'); const r = document.querySelector('.tab[data-tab="network"]').getBoundingClientRect();
  return "tabs scrollLeft=" + s.scrollLeft + " scrollWidth=" + s.scrollWidth + " clientWidth=" + s.clientWidth + " tab left=" + Math.round(r.left) + " right=" + Math.round(r.right); })()`))
			t.Errorf("%s: the selected Network tab is scrolled out of view (err=%v): %s", vp.name, err, dbg)
		}
	}

	// Reconnect: the device's frames get through again after the toggle.
	pingOK.Store(true)
	ctx, cancel := context.WithTimeout(browser, 60*time.Second)
	defer cancel()
	if err := chromedp.Do(ctx,
		chromedp.EmulateViewport(1440, 900),
		chromedp.Navigate(srv.URL+dashboard.Path+"#network"),
		chromedp.WaitVisible(row+` .net-reconnect`),
	); err != nil {
		t.Fatalf("reconnect setup: %v", err)
	}
	// Accept the confirmation the button asks for.
	if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(window.confirm = () => true, true)`)); err != nil {
		t.Fatalf("stub confirm: %v", err)
	}
	if err := chromedp.Do(ctx,
		chromedp.Click(row+` .net-reconnect`),
		chromedp.WaitVisible(row+` .net-state.ok`),
	); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
}
