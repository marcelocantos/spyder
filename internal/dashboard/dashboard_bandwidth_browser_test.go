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
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/coder/websocket"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"

	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/streamrelay"
)

// TestDashboard_StreamBandwidthInRealBrowser is the real-browser oracle for
// the Stream tab's Bandwidth table (🎯T283): a real relay session piping
// 30 KB frames shows as a live row with its frame size and Mbit/s, and the
// table fits a phone without horizontal page scroll.
func TestDashboard_StreamBandwidthInRealBrowser(t *testing.T) {
	chromePath := findChrome(t)
	relay := streamrelay.New()
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/server", relay.HandleServerSideband)
	mux.HandleFunc("/ws/server/wire/", relay.HandleServerWire)
	mux.HandleFunc("/stream/player/", relay.HandlePlayerConnect)
	mux.HandleFunc("/stream/servers", relay.HandleServerList)
	mux.HandleFunc("/stream/stats", relay.HandleStats)
	dash := dashboard.NewHandler()
	mux.Handle(dashboard.Path, dash)
	mux.Handle(dashboard.Path+"/", dash)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	sideband, _, err := websocket.Dial(ctx, base+"/ws/server?name=yourworld", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sideband.CloseNow()
	player, _, err := websocket.Dial(ctx, base+"/stream/player/yourworld", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer player.CloseNow()
	_, msg, err := sideband.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var attach struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(msg, &attach)
	wire, _, err := websocket.Dial(ctx, base+"/ws/server/wire/"+attach.SessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wire.CloseNow()

	// Pipe 30 KB frames at ~50 fps until the test ends.
	pumpCtx, stopPump := context.WithCancel(ctx)
	defer stopPump()
	go func() {
		for {
			if _, _, err := player.Read(pumpCtx); err != nil {
				return
			}
		}
	}()
	go func() {
		frame := make([]byte, 30_000)
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case <-tk.C:
				if wire.Write(pumpCtx, websocket.MessageBinary, frame) != nil {
					return
				}
			}
		}
	}()
	// Two full seconds of samples.
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := relay.Stats("yourworld", false)
		if len(st) == 1 && st[0].Relay.Seconds >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no samples: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx,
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

	row := `#bw-body tr[data-session="` + attach.SessionID + `"]`
	for _, vp := range []struct {
		name          string
		width, height int64
	}{{"desktop", 1440, 900}, {"phone", 375, 812}} {
		vctx, vcancel := context.WithTimeout(browser, 45*time.Second)
		defer vcancel()
		if err := chromedp.Do(vctx,
			chromedp.EmulateViewport(vp.width, vp.height),
			chromedp.Navigate(srv.URL+dashboard.Path+"?vp="+vp.name),
			chromedp.Click(`.tab[data-tab="stream"]`),
			chromedp.WaitVisible(row),
		); err != nil {
			t.Fatalf("%s: open stream tab: %v", vp.name, err)
		}
		if dir := os.Getenv("SPYDER_DASHBOARD_SHOTS"); dir != "" {
			if png, err := chromedp.Run(vctx, chromedp.FullScreenshot(100)); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "bandwidth-"+vp.name+".png"), png, 0o644)
			}
		}
		text, err := chromedp.Run(vctx, chromedp.Evaluate[string](`document.querySelector('`+row+`').innerText`))
		if err != nil {
			t.Fatal(err)
		}
		// 30 KB frames: the p50 frame size reads 30 KB; ~50 fps of them is
		// ~12 Mbit/s, so p50 is well above zero.
		for _, want := range []string{"yourworld", "live", "30 KB", "loopback"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: row missing %q: %q", vp.name, want, text)
			}
		}
		mbps, err := chromedp.Run(vctx, chromedp.Evaluate[float64](`parseFloat(document.querySelector('`+row+` td:nth-child(5)').innerText)`))
		if err != nil || mbps < 1 {
			t.Errorf("%s: Mbit/s p50 = %v (err %v), want ≥ 1: %q", vp.name, mbps, err, text)
		}
		overflow, err := chromedp.Run(vctx, chromedp.Evaluate[int](`Math.max(0, document.documentElement.scrollWidth - document.documentElement.clientWidth)`))
		if err != nil || overflow > 0 {
			t.Errorf("%s: horizontal page overflow %dpx (err %v); the table must scroll inside .net-wrap", vp.name, overflow, err)
		}
	}
}
