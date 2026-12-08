// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestNormalizePosture(t *testing.T) {
	for in, want := range map[string]string{
		"folded": PostureFolded, "Closed": PostureFolded,
		"unfolded": PostureUnfolded, "open": PostureUnfolded,
		"half_open": PostureHalfOpen, "half-open": PostureHalfOpen, "HALF_OPENED": PostureHalfOpen,
	} {
		if got, err := NormalizePosture(in); err != nil || got != want {
			t.Errorf("NormalizePosture(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := NormalizePosture("sideways"); err == nil || !strings.Contains(err.Error(), "folded, unfolded, half_open") {
		t.Errorf("bad posture error: %v", err)
	}
}

// The fixtures are real output: an API 37 pixel_fold emulator unfolded and
// folded, and a physical Pixel 11 Pro Fold.
func TestParseDeviceState(t *testing.T) {
	cases := []struct {
		file, committed, posture string
	}{
		{"device_state_opened.txt", "OPENED", PostureUnfolded},
		{"device_state_closed.txt", "CLOSED", PostureFolded},
		{"device_state_pixel11fold.txt", "OPENED", PostureUnfolded},
	}
	for _, c := range cases {
		committed, foldable := parseDeviceState(readFixture(t, c.file))
		if committed != c.committed || !foldable || androidStatePosture(committed) != c.posture {
			t.Errorf("%s: committed %q foldable %v posture %q", c.file, committed, foldable, androidStatePosture(committed))
		}
	}
	// A phone that does not fold lists only DEFAULT.
	flat := "Committed state: DeviceState{identifier=0, name='DEFAULT', app_accessible=true}\nSupported states: [\n  DeviceState{identifier=0, name='DEFAULT', app_accessible=true},\n]\n"
	if committed, foldable := parseDeviceState(flat); committed != "DEFAULT" || foldable {
		t.Errorf("flat phone: %q %v", committed, foldable)
	}
	for name, want := range map[string]string{"REAR_DISPLAY_STATE": PostureRearDisplay, "REAR_DISPLAY_OUTER_DEFAULT": PostureRearDisplay, "CONCURRENT_INNER_DEFAULT": PostureUnfolded, "DEFAULT": ""} {
		if got := androidStatePosture(name); got != want {
			t.Errorf("androidStatePosture(%s) = %q, want %q", name, got, want)
		}
	}
}

func TestParseAndroidDisplays(t *testing.T) {
	// Unfolded: logical display 0 is the inner panel. Folded: display 0
	// moves to the outer panel and the inner one becomes display 1, off.
	opened := parseAndroidDisplays(readFixture(t, "dumpsys_display_opened.txt"))
	closed := parseAndroidDisplays(readFixture(t, "dumpsys_display_closed.txt"))
	fold := parseAndroidDisplays(readFixture(t, "dumpsys_display_pixel11fold.txt"))
	check := func(name string, got []androidDisplay, want []Display, active string) {
		t.Helper()
		if !slices.Equal(publicDisplays(got), want) {
			t.Errorf("%s: displays %+v, want %+v", name, publicDisplays(got), want)
		}
		if a, ok := activeAndroidDisplay(got); !ok || a.ID != active {
			t.Errorf("%s: active %+v, want %s", name, a, active)
		}
	}
	check("emulator opened", opened, []Display{
		{ID: "0", Name: "Built-in Screen", Width: 2208, Height: 1840, On: true},
		{ID: "3", Name: "Built-in Screen", Width: 1080, Height: 2092, On: false},
	}, "0")
	check("emulator closed", closed, []Display{
		{ID: "0", Name: "Built-in Screen", Width: 1080, Height: 2092, On: true},
		{ID: "1", Name: "Built-in Screen", Width: 2208, Height: 1840, On: false},
	}, "0")
	check("Pixel 11 Pro Fold", fold, []Display{
		{ID: "0", Name: "Inner Display", Width: 2076, Height: 2152, On: true},
		{ID: "3", Name: "Outer Display", Width: 1080, Height: 2342, On: false},
	}, "0")
	if closed[0].physical != opened[1].physical {
		t.Errorf("folding should move display 0 to the outer panel: %s vs %s", closed[0].physical, opened[1].physical)
	}
}

// fakeFoldEmu is an emulator whose posture follows `adb emu` commands.
type fakeFoldEmu struct {
	t      *testing.T
	mu     sync.Mutex
	folded bool
	calls  []string
}

func (f *fakeFoldEmu) adb(_ context.Context, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := strings.Join(args[2:], " ")
	f.calls = append(f.calls, cmd)
	switch {
	case cmd == "emu fold":
		f.folded = true
		return []byte("OK\n"), nil, nil
	case cmd == "emu unfold":
		f.folded = false
		return []byte("OK\n"), nil, nil
	case strings.HasPrefix(cmd, "shell cmd device_state"):
		if f.folded {
			return []byte(readFixture(f.t, "device_state_closed.txt")), nil, nil
		}
		return []byte(readFixture(f.t, "device_state_opened.txt")), nil, nil
	case cmd == "shell dumpsys display":
		if f.folded {
			return []byte(readFixture(f.t, "dumpsys_display_closed.txt")), nil, nil
		}
		return []byte(readFixture(f.t, "dumpsys_display_opened.txt")), nil, nil
	case cmd == "shell screencap -p":
		// Through `adb shell` the warning arrives on stderr and the image
		// is the first display found, here the inactive one.
		return append(slices.Clone(pngSignature), "first-found"...), []byte(screencapWarning + " were found, but no display id was specified!\n"), nil
	case strings.HasPrefix(cmd, "shell screencap -p -d "):
		return append(slices.Clone(pngSignature), []byte(strings.TrimPrefix(cmd, "shell screencap -p -d "))...), nil, nil
	}
	f.t.Errorf("unexpected adb %s", cmd)
	return nil, []byte("unexpected"), nil
}

func TestSetPostureFoldsAnEmulatorAndWaitsForTheDisplays(t *testing.T) {
	f := &fakeFoldEmu{t: t}
	defer SetAndroidAdbForTest(f.adb)()
	a := NewAndroidAdapter()
	st, err := a.SetPosture(context.Background(), "emulator-5580", "folded")
	if err != nil {
		t.Fatal(err)
	}
	if st.Posture != PostureFolded || st.DeviceState != "CLOSED" || st.Width != 1080 || st.Height != 2092 {
		t.Fatalf("folded: %+v", st)
	}
	if !slices.Contains(f.calls, "emu fold") {
		t.Fatalf("no fold sent: %v", f.calls)
	}
	st, err = a.SetPosture(context.Background(), "emulator-5580", "open")
	if err != nil || st.Posture != PostureUnfolded || st.Width != 2208 {
		t.Fatalf("unfolded: %+v %v", st, err)
	}
}

func TestSetPostureFailsClosedOnAPhysicalFoldable(t *testing.T) {
	f := &fakeFoldEmu{t: t}
	defer SetAndroidAdbForTest(f.adb)()
	st, err := NewAndroidAdapter().SetPosture(context.Background(), "66211FDDJ000ZX", "folded")
	if err == nil || !strings.Contains(err.Error(), "cannot be forced on a physical device") || !strings.Contains(err.Error(), "unfolded") {
		t.Fatalf("err %v", err)
	}
	if st.Posture != PostureUnfolded {
		t.Fatalf("should report the current posture: %+v", st)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "emu") {
			t.Fatalf("sent a console command to a physical device: %v", f.calls)
		}
	}
}

func TestSetPostureRefusesANonFoldable(t *testing.T) {
	defer SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		return []byte("Committed state: DeviceState{identifier=0, name='DEFAULT', app_accessible=true}\n"), nil, nil
	})()
	_, err := NewAndroidAdapter().SetPosture(context.Background(), "emulator-5554", "folded")
	if err == nil || !strings.Contains(err.Error(), "not a foldable") || !strings.Contains(err.Error(), "pixel_fold") {
		t.Fatalf("err %v", err)
	}
}

// screencap on a device with two displays prepends a warning to the PNG;
// the screenshot must capture the active display by id instead.
func TestScreenshotOnATwoDisplayDeviceCapturesTheActiveDisplay(t *testing.T) {
	f := &fakeFoldEmu{t: t, folded: true}
	defer SetAndroidAdbForTest(f.adb)()
	a := NewAndroidAdapter()
	res, err := a.ScreenshotDisplay(context.Background(), "emulator-5580", "")
	if err != nil {
		t.Fatal(err)
	}
	closed := parseAndroidDisplays(readFixture(t, "dumpsys_display_closed.txt"))
	if !bytes.HasPrefix(res.PNG, pngSignature) || !bytes.HasSuffix(res.PNG, []byte(closed[0].physical)) || res.Display != "0" || len(res.Displays) != 2 {
		t.Fatalf("got display %q displays %d png %q", res.Display, len(res.Displays), res.PNG)
	}
	res, err = a.ScreenshotDisplay(context.Background(), "emulator-5580", "1")
	if err != nil || !bytes.HasSuffix(res.PNG, []byte(closed[1].physical)) || res.Display != "1" {
		t.Fatalf("display 1: %q %v", res.PNG, err)
	}
	if _, err := a.ScreenshotDisplay(context.Background(), "emulator-5580", "7"); err == nil || !strings.Contains(err.Error(), "displays: 0, 1") {
		t.Fatalf("unknown display: %v", err)
	}
}

func TestParseSimDisplays(t *testing.T) {
	msg := "An error was encountered processing the command (domain=NSPOSIXErrorDomain, code=22):\nCannot choose between 2 displays. Specify one with --display:\n    --display=3  LCD-1 (primary-1) 2007x2853\n    --display=1  LCD (primary) 1398x2034\n"
	got := parseSimDisplays(msg)
	want := []Display{
		{ID: "3", Name: "LCD-1 (primary-1)", Width: 2007, Height: 2853, On: true},
		{ID: "1", Name: "LCD (primary)", Width: 1398, Height: 2034, On: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
}
