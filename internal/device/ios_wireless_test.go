// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"howett.net/plist"
)

func TestCoreDeviceNetworkIdentity(t *testing.T) {
	ids, err := networkDevices([]byte(`{"result":{"devices":[
 {"properties":{"hardware":{"udid":"A","reality":"physical"},"connection":{"transportType":"localNetwork","pairingState":"paired","state":"disconnected"}}},
 {"properties":{"hardware":{"udid":"B","reality":"physical"},"connection":{"transportType":"wired","pairingState":"paired"}}},
 {"properties":{"hardware":{"udid":"C","reality":"physical"},"connection":{"transportType":"localNetwork","pairingState":"unpaired"}}}
 ]}}`))
	if err != nil || len(ids) != 1 || !ids["A"] {
		t.Fatal(ids, err)
	}
}
func TestCoreDeviceAudioEvidence(t *testing.T) {
	app := coreApp{URL: "file:///private/var/containers/Bundle/Application/A/Test.app/"}
	other := coreProcess{"file:///private/var/containers/Bundle/Application/B/Test.app/Test", 42}
	if _, err := corePID(app, []coreProcess{other}); !errors.Is(err, errIOSAppStopped) {
		t.Fatal(err)
	}
	if _, err := corePID(app, []coreProcess{other, {}}); err == nil || errors.Is(err, errIOSAppStopped) {
		t.Fatal("incomplete census was considered silent")
	}
	if pid, err := corePID(app, []coreProcess{other, {app.URL + "Test", 43}}); pid != 43 || err != nil {
		t.Fatal(pid, err)
	}
}
func TestCoreDeviceGuard(t *testing.T) {
	refused := errors.New("busy")
	for _, action := range []string{"install", "launch"} {
		err := Mutate(WithUnattended(t.Context()), "no-device", action, func(context.Context) error { return refused }, func(context.Context) (Staged, error) { return coreChange("no-device", action, "fixture", nil), nil })
		if !errors.Is(err, refused) {
			t.Fatal(err)
		}
	}
}

// Exercise the network provider itself even when the lab phone is wired.
// The USB provider independently verifies the outcome and cleans up.
func TestCoreDeviceInstall_Live(t *testing.T) {
	dir := os.Getenv("SPYDER_LIVE_CORE_FIXTURE")
	if dir == "" {
		t.Skip("requires signed disposable fixture and lab pool")
	}
	const id = "00008110-0014182E0AC2801E"
	const pkg = "com.marcelocantos.spyder.idlefixture"
	const owner = "coredevice-install-test"
	path := filepath.Join(dir, "1.app")
	raw, err := os.ReadFile(filepath.Join(path, "Info.plist"))
	if err != nil {
		t.Fatal(err)
	}
	var info struct{ CFBundleIdentifier string }
	if _, err := plist.Unmarshal(raw, &info); err != nil || info.CFBundleIdentifier != pkg {
		t.Fatal("wrong app")
	}
	run := func(verb string, args ...string) {
		t.Helper()
		if b, e := exec.Command("spyder", append([]string{verb, "Minicades Test iPhone", "--as", owner}, args...)...).CombinedOutput(); e != nil {
			t.Fatalf("%s: %v %s", verb, e, b)
		}
	}
	run("reserve", "--ttl", "180")
	defer run("release")
	ctx := WithUnattended(t.Context())
	a := NewIOSAdapter()
	if _, err := a.AppVersion(ctx, id, pkg); !errors.Is(err, ErrAppNotInstalled) {
		t.Fatalf("fixture must be absent: %v", err)
	}
	if ok, why, err := Usable(ctx, "ios", id); err != nil || !ok {
		t.Fatal(why, err)
	}
	ready := time.Now()
	defer func() {
		if _, err := a.AppVersion(ctx, id, pkg); errors.Is(err, ErrAppNotInstalled) {
			return
		}
		if err := a.UninstallApp(id, pkg); err != nil {
			t.Error(err)
		}
	}()
	guard := func(ctx context.Context) error {
		uses, err := coreAudio(ctx, id, []string{pkg})
		if err != nil {
			return err
		}
		if len(uses) != 1 || uses[0].Kind != AudioSilent {
			return errors.New("no evidence of silence")
		}
		t.Logf("unlocked probe to install guard passed: %v", time.Since(ready))
		return nil
	}
	if err := Mutate(ctx, id, "install", guard, func(context.Context) (Staged, error) { return coreChange(id, "install", path, nil), nil }); err != nil {
		t.Fatal(err)
	}
	if v, err := a.AppVersion(ctx, id, pkg); err != nil || v.Build != "1" {
		t.Fatal(v, err)
	}
	uses, err := coreAudio(ctx, id, []string{pkg})
	if err != nil || len(uses) != 1 || uses[0].Kind != AudioSilent || uses[0].Source != AudioFromSystem {
		t.Fatal(uses, err)
	}
	if err := Mutate(ctx, id, "launch", func(ctx context.Context) error {
		if ok, why, err := Usable(ctx, "ios", id); err != nil || !ok {
			return errors.New("lab phone unavailable: " + why)
		}
		return nil
	}, func(context.Context) (Staged, error) {
		return coreChange(id, "launch", pkg, map[string]string{"TEST": "1"}), nil
	}); err != nil {
		t.Fatal(err)
	}
	apps, err := coreApps(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := coreProcesses(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if pid, err := corePID(apps[pkg], ps); err != nil || pid <= 0 {
		t.Fatal(pid, err)
	}
}

// A build goes over Wi-Fi in more than the 32 s that bounds a listing.
func TestCoreDeviceInstallIsNotBoundedLikeAListing(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	script := "#!/bin/sh\necho \"$@\" > " + log + "\n"
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := Mutate(WithUnattended(t.Context()), "no-device", "install", func(context.Context) error { return nil }, func(context.Context) (Staged, error) {
		return coreChange("no-device", "install", "/x/App.app", nil), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(raw))
	for i, f := range fields {
		if f == "--timeout" && i+1 < len(fields) {
			n, err := strconv.Atoi(fields[i+1])
			if err != nil || n < 300 {
				t.Fatalf("install given %q s, want at least 300: %s", fields[i+1], raw)
			}
			return
		}
	}
	t.Fatalf("no --timeout in %s", raw)
}

// Refreshes forced by Bonjour (any host can advertise) or by several
// waiters share one census.
func TestNetworkCensusIsRateLimited(t *testing.T) {
	calls := 0
	old := listNetwork
	defer func() {
		listNetwork = old
		networkIOS.Lock()
		networkIOS.until, networkIOS.last, networkIOS.ids = time.Time{}, time.Time{}, nil
		networkIOS.Unlock()
	}()
	listNetwork = func(context.Context) ([]byte, []byte, error) {
		calls++
		return []byte(`{"result":{"devices":[{"properties":{"hardware":{"udid":"A","reality":"physical"},"connection":{"transportType":"localNetwork","pairingState":"paired"}}}]}}`), nil, nil
	}
	networkIOS.Lock()
	networkIOS.until, networkIOS.last, networkIOS.ids = time.Time{}, time.Time{}, nil
	networkIOS.Unlock()
	for range 5 {
		if ok, err := IOSNetworkAvailable(t.Context(), "A", true); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if calls != 1 {
		t.Fatalf("census ran %d times for 5 forced refreshes in a row", calls)
	}
}

func TestUnattendedNegativeProbe(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const id = "quiet"
	ctx := AllowWireless(WithUnattended(t.Context()))
	old := listNetwork
	defer func() {
		listNetwork = old
		networkIOS.Lock()
		networkIOS.ids, networkIOS.last, networkIOS.until, networkIOS.err = nil, time.Time{}, time.Time{}, nil
		networkIOS.Unlock()
		lockedNetwork.Delete(id)
	}()
	census := func(udid string) {
		listNetwork = func(context.Context) ([]byte, []byte, error) {
			return []byte(`{"result":{"devices":[{"properties":{"hardware":{"udid":"` + udid + `","reality":"physical"},"connection":{"transportType":"localNetwork","pairingState":"paired"}}}]}}`), nil, nil
		}
		networkIOS.Lock()
		networkIOS.until = time.Time{}
		networkIOS.Unlock()
		if ok, err := IOSNetworkAvailable(ctx, id, false); ok != (udid == id) || err != nil {
			t.Fatal(ok, err)
		}
	}
	census(id)
	for _, fail := range []bool{false, true} {
		lockedNetwork.Delete(id)
		stub := "exit 1"
		if !fail {
			stub = "echo '" + strings.Replace(devicectlLockUnlocked, `"passcodeRequired": false`, `"passcodeRequired": true`, 1) + "'"
		}
		if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte("#!/bin/sh\n"+stub+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
		if ok, _, err := iosUsable(ctx, id); ok || (err != nil) != fail {
			t.Fatal(ok, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte("#!/bin/sh\necho '"+devicectlLockUnlocked+"'\n"), 0755); err != nil {
			t.Fatal(err)
		}
		if ok, _, err := iosUsable(ctx, id); ok || (err != nil) != fail {
			t.Errorf("second probe bypassed backoff: %v %v", ok, err)
		}
		if ok, _, err := iosUsable(t.Context(), id); !ok || err != nil {
			t.Fatal("manual check blocked", err)
		}
		census("other")
		if ok, _, _ := iosUsable(ctx, id); ok {
			t.Fatal("missing route bypassed wireless backoff")
		}
		census(id)
		if ok, _, err := iosUsable(ctx, id); !ok || err != nil {
			t.Fatal("return did not prompt a fresh check", err)
		}
	}
}

func TestWirelessProbeSchedule(t *testing.T) {
	var p networkLockProbe
	start := time.Now()
	calls := 0
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += 3 * time.Second {
		now := start.Add(elapsed)
		if p.due(now) {
			calls++
			p.record(now, "locked", nil)
		}
	}
	if calls != 30 {
		t.Fatalf("%d probes in an idle hour", calls)
	}
	now := start.Add(time.Hour)
	p.record(now, "", errors.New("unreachable"))
	if p.due(now.Add(9*time.Minute)) || !p.due(now.Add(10*time.Minute)) {
		t.Fatal("wrong error backoff")
	}
	p.away.Store(true)
	if !p.due(now.Add(time.Second)) {
		t.Fatal("return did not override error")
	}
	now = now.Add(time.Second)
	p.record(now, "locked", nil)
	p.away.Store(true)
	if p.due(now.Add(time.Second)) || !p.due(now.Add(9*time.Second)) {
		t.Fatal("flap restarted burst or missed fast retry")
	}
	p.record(now.Add(time.Minute), "locked", nil)
	if p.due(now.Add(90 * time.Second)) {
		t.Fatal("burst did not end")
	}
}

// An order that is up to date stops asking a phone anything while its
// link is unchanged. Over Wi-Fi the link is the phone's presence on the
// network, which only a successful census can end: a failed one, another
// phone arriving or a replayed Bonjour record is not a reconnect.
func TestIOSNetworkLinkChangesOnlyWhenTheDeviceLeavesTheNetwork(t *testing.T) {
	const id = "A"
	ctx := AllowWireless(WithUnattended(t.Context()))
	old := listNetwork
	defer func() {
		listNetwork = old
		networkIOS.Lock()
		networkIOS.ids, networkIOS.last, networkIOS.until, networkIOS.err = nil, time.Time{}, time.Time{}, nil
		networkIOS.present, networkIOS.generation = nil, nil
		networkIOS.Unlock()
	}()
	networkIOS.Lock()
	networkIOS.present, networkIOS.generation = nil, nil
	networkIOS.Unlock()
	census := func(fail bool, udids ...string) string {
		listNetwork = func(context.Context) ([]byte, []byte, error) {
			if fail {
				return nil, []byte("CoreDevice is busy"), errors.New("exit status 1")
			}
			var devs []string
			for _, u := range udids {
				devs = append(devs, `{"properties":{"hardware":{"udid":"`+u+`","reality":"physical"},"connection":{"transportType":"localNetwork","pairingState":"paired"}}}`)
			}
			return []byte(`{"result":{"devices":[` + strings.Join(devs, ",") + `]}}`), nil, nil
		}
		networkIOS.Lock()
		networkIOS.until = time.Time{}
		networkIOS.Unlock()
		return IOSNetworkLink(ctx, id)
	}
	first := census(false, id)
	if first == "" {
		t.Fatal("a phone on the network has no link")
	}
	if got := census(false, id, "B"); got != first {
		t.Fatalf("another phone arriving changed the link: %q -> %q", first, got)
	}
	if got := census(true); got != "" {
		t.Fatalf("a failed census gave %q", got)
	}
	if got := census(false, id); got != first {
		t.Fatalf("a failed census counted as a departure: %q -> %q", first, got)
	}
	if got := census(false, "B"); got != "" {
		t.Fatalf("a phone that left has link %q", got)
	}
	if got := census(false, id); got == "" || got == first {
		t.Fatalf("the phone came back on link %q, which was %q before it left", got, first)
	}
	if IOSNetworkLink(t.Context(), id) != "" {
		t.Fatal("a manual request has a wireless link")
	}
}

// Every contact spyder makes on its own account is readable from the log,
// so how often a phone is woken can be counted rather than guessed. What a
// person asked for is not logged here.
func TestUnattendedContactsAreLogged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte("#!/bin/sh\necho '"+devicectlLockUnlocked+"'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	if _, err := devicectlLockState(t.Context(), "PHONE"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "device contact") {
		t.Fatalf("a manual request was logged as a background contact: %s", buf.String())
	}
	if _, err := devicectlLockState(WithUnattended(t.Context()), "PHONE"); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); strings.Count(got, "device contact") != 1 || !strings.Contains(got, "device=PHONE") || !strings.Contains(got, "via=devicectl") {
		t.Fatalf("log = %q", got)
	}
}
