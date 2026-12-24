// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/standing"
	"github.com/marcelocantos/spyder/internal/testhome"
	"howett.net/plist"
)

var liveIOSInstall = flag.Bool("spyder-live-ios-install", false, "reserve the lab iPhone for the stopped-app journey")

// TestIOSInstallBeforeLaunch_Live exercises the CLI, isolated daemon, both
// schedulers and real iOS services without starting fleet watchers. Build
// ios/BouncingBall with the disposable bundle below and CFBundleVersion
// 1, 2 and 3. The app has no BusyFile. Never replace a pre-existing copy.
func TestIOSInstallBeforeLaunch_Live(t *testing.T) {
	if !*liveIOSInstall {
		t.Skip("make test-ios-install-before-launch in the lab pool")
	}
	const alias = "Minicades Test iPhone"
	const bundle = "com.marcelocantos.spyder.idlefixture"
	dir := os.Getenv("SPYDER_LIVE_IOS_FIXTURE")
	if !filepath.IsAbs(dir) {
		t.Fatal("expected an absolute fixture directory")
	}
	build := func(v string) string {
		app := filepath.Join(dir, v+".app")
		raw, err := os.ReadFile(filepath.Join(app, "Info.plist"))
		if err != nil {
			t.Fatal(err)
		}
		var info struct{ CFBundleIdentifier, CFBundleVersion string }
		if _, err := plist.Unmarshal(raw, &info); err != nil || info.CFBundleIdentifier != bundle || info.CFBundleVersion != v {
			t.Fatalf("wrong fixture %s: %+v %v", app, info, err)
		}
		return app
	}
	first, second, third := build("1"), build("2"), build("3")
	run := func(bin string, args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		return out
	}
	var lab inventory.Entry
	if err := json.Unmarshal(run("spyder", "resolve", alias, "--json"), &lab); err != nil || lab.Alias != alias || lab.Platform != "ios" || lab.IOSUUID == "" || lab.Attrs["role"] != "ios-phone-modern" || lab.Personal() {
		t.Fatalf("could not verify lab iPhone: %v", err)
	}
	const owner = "spyder-ios-install-before-launch"
	release := exec.Command("spyder", "release", alias, "--as", owner)
	release.Env = os.Environ()
	run("spyder", "reserve", alias, "--as", owner, "--ttl", "240")
	defer func() {
		if out, err := release.CombinedOutput(); err != nil {
			t.Errorf("release: %v %s", err, out)
		}
	}()
	state := t.TempDir()
	testhome.Data(t, state)
	t.Setenv(requester.ThreadEnv, "")
	raw, err := json.Marshal([]inventory.Entry{lab})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.InventoryPath(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	id := lab.IOSUUID
	ios := device.NewIOSAdapter()
	if ok, why, err := device.Usable(ctx, "ios", id); err != nil || !ok {
		t.Fatalf("lab iPhone unavailable: %s %v", why, err)
	}
	if _, err := ios.AppVersion(ctx, id, bundle); !errors.Is(err, device.ErrAppNotInstalled) {
		t.Fatalf("fixture must be absent: %v", err)
	}
	defer func() {
		if _, err := ios.AppVersion(t.Context(), id, bundle); errors.Is(err, device.ErrAppNotInstalled) {
			return
		}
		if err := ios.UninstallApp(id, bundle); err != nil {
			t.Errorf("remove disposable fixture: %v", err)
		}
		if _, err := ios.AppVersion(t.Context(), id, bundle); !errors.Is(err, device.ErrAppNotInstalled) {
			t.Errorf("fixture removal unverified: %v", err)
		} else {
			t.Log("verified disposable fixture absent after uninstall")
		}
	}()
	var wg sync.WaitGroup
	mux, _, handler, logs, channels := Build(Config{Background: &wg})
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("SPYDER_DAEMON_URL", server.URL)
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer hook.Close()
	wg.Go(func() { handler.RunPending(ctx) })
	wg.Go(func() { handler.RunStanding(ctx) })
	defer func() { cancel(); wg.Wait(); logs.Close(); channels.Close() }()
	cli := func(args ...string) []byte { return run("../../bin/spyder", args...) }
	verify := func(want string) {
		t.Helper()
		v, err := ios.AppVersion(ctx, id, bundle)
		if err != nil || v.Build != want {
			t.Fatalf("expected build %s: %+v %v", want, v, err)
		}
		uses, err := ios.AudioInUse(device.WithUnattended(ctx), id, []string{bundle})
		if err != nil || len(uses) != 1 || uses[0].Kind != device.AudioSilent || uses[0].Source != device.AudioFromSystem {
			t.Fatalf("build %s should be stopped: %+v %v", want, uses, err)
		}
		t.Logf("build %s installed, %s", want, uses[0].Detail)
	}
	cli("install", alias, first)
	verify("1")
	cli("pending", "add", alias, "--install", second, "--when", "usable", "--webhook-url", hook.URL)
	for {
		var actions []pending.Action
		out := cli("pending", "list")
		if err := json.Unmarshal(out, &actions); err != nil || len(actions) != 1 {
			t.Fatal(string(out))
		}
		a := actions[0]
		if a.State == pending.StateDone && a.Attempts == 1 && slices.Equal(a.Steps, []string{"install"}) {
			t.Logf("pending: attempts=%d steps=%v", a.Attempts, a.Steps)
			break
		}
		if !a.Active() || a.Attempts > 1 || ctx.Err() != nil {
			t.Fatal(string(out))
		}
		time.Sleep(500 * time.Millisecond)
	}
	verify("2")
	// The default requests a guarded launch. Exercise install-only even
	// on platforms where the foreground guard would withhold that launch.
	cli("order", "add", "--device", alias, "--bundle-id", bundle, "--glob", third, "--when", "usable",
		"--launch", "false", "--relaunch", "false", "--webhook-url", hook.URL)
	for {
		var orders []standing.Order
		out := cli("order", "list")
		if err := json.Unmarshal(out, &orders); err != nil || len(orders) != 1 {
			t.Fatal(string(out))
		}
		if orders[0].Launch || orders[0].Relaunch {
			t.Fatalf("expected an install-only order: %s", out)
		}
		s := orders[0].Status[alias]
		if s.State == standing.StateInstalled || s.State == standing.StateUpToDate {
			if s.Installs != 1 {
				t.Fatalf("expected one standing install: %s", out)
			}
			t.Logf("standing: installs=%d launch=false relaunch=false", s.Installs)
			break
		}
		if s.State == standing.StateFailed || s.State == standing.StateDeferred || ctx.Err() != nil {
			t.Fatal(string(out))
		}
		time.Sleep(500 * time.Millisecond)
	}
	verify("3")

	// Positive control: the very same executable must be found when
	// running, or an identity mismatch could have passed every check.
	cli("launch-app", alias, bundle)
	pid, err := ios.AppPIDContext(ctx, id, bundle)
	if err != nil || pid <= 0 {
		t.Fatalf("running fixture not found: pid=%d err=%v", pid, err)
	}
	uses, err := ios.AudioInUse(device.WithUnattended(ctx), id, []string{bundle})
	if err != nil || len(uses) != 1 || uses[0].Kind != device.AudioUnknown {
		t.Fatalf("running fixture publishes no audio status: %+v %v", uses, err)
	}
	t.Logf("deliberate launch after both updates: pid=%d, %s", pid, uses[0].Detail)
	cli("terminate-app", alias, bundle)
}

// TestT327InstallOnlyOrderOffline runs without a device: the real CLI and
// an isolated daemon must store an install-only order (no launch, no
// relaunch) exactly as the live journey asks for it. It starts no
// scheduler, so it never touches a device.
func TestT327InstallOnlyOrderOffline(t *testing.T) {
	const alias = "OfflineFixture"
	const bundle = "com.marcelocantos.spyder.idlefixture"
	third := filepath.Join(t.TempDir(), "3.app") // an order only stores its glob
	if _, err := os.Stat("../../bin/spyder"); err != nil {
		t.Skip("needs bin/spyder (make build)")
	}
	testhome.Data(t, t.TempDir())
	t.Setenv(requester.ThreadEnv, "")
	raw, err := json.Marshal([]inventory.Entry{{Alias: alias, Platform: "ios", IOSUUID: "OFFLINE-T327-NO-DEVICE"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.InventoryPath(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	mux, _, _, logs, channels := Build(Config{Background: &wg})
	defer logs.Close()
	defer channels.Close()
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("SPYDER_DAEMON_URL", server.URL)
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer hook.Close()
	cli := func(args ...string) []byte {
		out, err := exec.CommandContext(t.Context(), "../../bin/spyder", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		return out
	}
	cli("order", "add", "--device", alias, "--bundle-id", bundle, "--glob", third, "--when", "usable",
		"--launch", "false", "--relaunch", "false", "--webhook-url", hook.URL)
	var orders []standing.Order
	out := cli("order", "list")
	if err := json.Unmarshal(out, &orders); err != nil || len(orders) != 1 || orders[0].Launch || orders[0].Relaunch || orders[0].BundleID != bundle || orders[0].When != "usable" {
		t.Fatalf("bad order: %s", out)
	}
	t.Log("Real CLI and isolated daemon persisted launch=false relaunch=false when=usable; no scheduler started")
}
