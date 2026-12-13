// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Posture and per-display screenshots on Android (🎯T296). The device_state
// service names the fold state; `dumpsys display` lists the logical
// displays, and on a foldable logical display 0 moves to whichever panel
// is in use. An emulator's console folds it (`adb emu fold|unfold|posture`);
// a physical device's posture cannot be forced.

const (
	// postureSettleTimeout bounds the wait for a posture change to show in
	// the device state and the displays.
	postureSettleTimeout = 20 * time.Second
	posturePollInterval  = 250 * time.Millisecond

	// emuPostureHalfOpen is the emulator console's posture number for
	// half-open (1 closed, 2 half-opened, 3 opened).
	emuPostureHalfOpen = "2"
)

// androidStatePosture maps device_state names onto postures. The Pixel
// Fold family names its states CLOSED, HALF_OPENED, OPENED,
// REAR_DISPLAY_STATE, CONCURRENT_INNER_DEFAULT and
// REAR_DISPLAY_OUTER_DEFAULT; the emulator says REAR_DISPLAY_MODE.
func androidStatePosture(name string) string {
	switch name {
	case "CLOSED", "FOLDED":
		return PostureFolded
	case "HALF_OPENED", "HALF_FOLDED":
		return PostureHalfOpen
	case "OPENED", "OPEN", "FLAT", "CONCURRENT_INNER_DEFAULT":
		return PostureUnfolded
	}
	if strings.HasPrefix(name, "REAR_DISPLAY") {
		return PostureRearDisplay
	}
	return ""
}

var (
	committedStateRe  = regexp.MustCompile(`Committed state: DeviceState\{identifier=\d+, name='([^']*)'`)
	deviceStateNameRe = regexp.MustCompile(`DeviceState\{identifier=\d+, name='([^']*)'`)

	displayInfoRe   = regexp.MustCompile(`mBaseDisplayInfo=DisplayInfo\{"([^"]*)", displayId (\d+)`)
	displayRealRe   = regexp.MustCompile(`\breal (\d+) x (\d+)`)
	displayStateRe  = regexp.MustCompile(`, state ([A-Z_]+),`)
	displayUniqueRe = regexp.MustCompile(`uniqueId "local:(\d+)"`)
)

// parseDeviceState reads `cmd device_state state` followed by
// `cmd device_state print-states`: the committed state's name and whether
// any supported state is a fold posture.
func parseDeviceState(out string) (committed string, foldable bool) {
	if m := committedStateRe.FindStringSubmatch(out); m != nil {
		committed = m[1]
	}
	for _, m := range deviceStateNameRe.FindAllStringSubmatch(out, -1) {
		if p := androidStatePosture(m[1]); p == PostureFolded || p == PostureHalfOpen {
			foldable = true
		}
	}
	return committed, foldable
}

// androidDisplay is one logical display from `dumpsys display`.
type androidDisplay struct {
	Display
	physical string // physical display id, for screencap -d
}

// parseAndroidDisplays reads the logical displays backed by a physical
// panel from `dumpsys display`, in logical id order.
func parseAndroidDisplays(out string) []androidDisplay {
	var displays []androidDisplay
	seen := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		m := displayInfoRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		u := displayUniqueRe.FindStringSubmatch(line)
		if u == nil || seen[m[2]] {
			continue // virtual or overlay display, or listed twice
		}
		seen[m[2]] = true
		d := androidDisplay{Display: Display{ID: m[2], Name: m[1]}, physical: u[1]}
		if r := displayRealRe.FindStringSubmatch(line); r != nil {
			d.Width, _ = strconv.Atoi(r[1])
			d.Height, _ = strconv.Atoi(r[2])
		}
		if s := displayStateRe.FindStringSubmatch(line); s != nil {
			d.On = s[1] == "ON"
		}
		displays = append(displays, d)
	}
	slices.SortFunc(displays, func(a, b androidDisplay) int {
		x, _ := strconv.Atoi(a.ID)
		y, _ := strconv.Atoi(b.ID)
		return x - y
	})
	return displays
}

// activeAndroidDisplay is the lowest-numbered display that is on, else the
// first display.
func activeAndroidDisplay(displays []androidDisplay) (androidDisplay, bool) {
	for _, d := range displays {
		if d.On {
			return d, true
		}
	}
	if len(displays) > 0 {
		return displays[0], true
	}
	return androidDisplay{}, false
}

func publicDisplays(displays []androidDisplay) []Display {
	out := make([]Display, len(displays))
	for i, d := range displays {
		out[i] = d.Display
	}
	return out
}

func (a *AndroidAdapter) displays(ctx context.Context, id string) ([]androidDisplay, error) {
	out, stderr, err := androidAdb(ctx, "-s", id, "shell", "dumpsys", "display")
	if err != nil {
		return nil, fmt.Errorf("dumpsys display: %v: %s", err, truncate(string(stderr), 160))
	}
	return parseAndroidDisplays(string(out)), nil
}

// Posture reports the fold state and the displays. A device without the
// device_state service (Android 11 and older) is reported as not foldable.
func (a *AndroidAdapter) Posture(ctx context.Context, id string) (PostureStatus, error) {
	if id == "" {
		return PostureStatus{}, errors.New("device identifier is empty")
	}
	out, stderr, err := androidAdb(ctx, "-s", id, "shell", "cmd device_state state; cmd device_state print-states")
	if isAndroidDeviceNotConnected(string(stderr) + " " + string(out)) {
		return PostureStatus{}, fmt.Errorf("device not connected: %s", id)
	}
	if err != nil && len(out) == 0 {
		return PostureStatus{}, fmt.Errorf("device_state: %v: %s", err, truncate(string(stderr), 160))
	}
	committed, foldable := parseDeviceState(string(out))
	st := PostureStatus{DeviceState: committed, Foldable: foldable, Posture: androidStatePosture(committed)}
	if !foldable {
		st.Posture = ""
		return st, nil
	}
	displays, err := a.displays(ctx, id)
	if err != nil {
		return st, err
	}
	st.Displays = publicDisplays(displays)
	if d, ok := activeAndroidDisplay(displays); ok {
		st.Width, st.Height = d.Width, d.Height
	}
	return st, nil
}

// SetPosture folds, unfolds or half-opens a foldable emulator and returns
// once the device state and displays have settled.
func (a *AndroidAdapter) SetPosture(ctx context.Context, id, posture string) (PostureStatus, error) {
	want, err := NormalizePosture(posture)
	if err != nil {
		return PostureStatus{}, err
	}
	cur, err := a.Posture(ctx, id)
	if err != nil {
		return PostureStatus{}, err
	}
	if !cur.Foldable {
		return cur, fmt.Errorf("%s is not a foldable (device_state lists no folded or half-open state); create a foldable emulator with emu_create device_profile=pixel_fold (or pixel_9_pro_fold, pixel_10_pro_fold)", id)
	}
	if !isEmulatorSerial(id) {
		return cur, fmt.Errorf("posture cannot be forced on a physical device; %s is %s now (fold it by hand, or use a foldable emulator)", id, describePosture(cur))
	}
	var console []string
	switch want {
	case PostureFolded:
		console = []string{"fold"}
	case PostureUnfolded:
		console = []string{"unfold"}
	case PostureHalfOpen:
		console = []string{"posture", emuPostureHalfOpen}
	}
	out, stderr, err := mutatingAdb(ctx, "posture", append([]string{"-s", id, "emu"}, console...)...)
	if err != nil {
		return cur, fmt.Errorf("adb emu %s: %v: %s", strings.Join(console, " "), err, truncate(string(stderr), 160))
	}
	if reply := strings.TrimSpace(string(out)); strings.HasPrefix(reply, "KO") {
		hint := ""
		if strings.Contains(reply, "unknown command") {
			// Before the console authenticates, only auth and help exist.
			hint = " (the emulator console accepts commands only after adb authenticates with ~/.emulator_console_auth_token; check HOME for the process running adb)"
		}
		return cur, fmt.Errorf("emulator refused %q: %s%s", strings.Join(console, " "), reply, hint)
	}
	// device_state caches the posture; a read after this must see the
	// new one.
	a.mu.Lock()
	delete(a.cache, id)
	a.mu.Unlock()
	return a.settlePosture(ctx, id, want)
}

// settlePosture polls until the device reports want and two successive
// readings of the displays agree.
func (a *AndroidAdapter) settlePosture(ctx context.Context, id, want string) (PostureStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, postureSettleTimeout)
	defer cancel()
	var prev PostureStatus
	matched := false
	for {
		st, err := a.Posture(ctx, id)
		if err == nil && st.Posture == want {
			if matched && sameDisplays(prev.Displays, st.Displays) && st.Width > 0 {
				return st, nil
			}
			matched, prev = true, st
		} else {
			matched = false
			if err == nil {
				prev = st
			}
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return prev, fmt.Errorf("posture did not settle on %s: %w", want, err)
			}
			return prev, fmt.Errorf("posture did not settle on %s within %s; the device reports %s", want, postureSettleTimeout, describePosture(prev))
		case <-time.After(posturePollInterval):
		}
	}
}

func sameDisplays(a, b []Display) bool {
	return slices.Equal(a, b)
}

func describePosture(st PostureStatus) string {
	switch {
	case st.Posture != "":
		return st.Posture
	case st.DeviceState != "":
		return "in device state " + st.DeviceState
	}
	return "in an unknown posture"
}

// screencapWarning is what screencap prints ahead of the image when a
// device has several displays and none was chosen.
const screencapWarning = "[Warning] Multiple displays"

// ScreenshotDisplay captures one display: the active one when display is
// empty, otherwise the logical display id (as listed by posture) or the
// physical display id.
func (a *AndroidAdapter) ScreenshotDisplay(ctx context.Context, id, display string) (ScreenshotResult, error) {
	if display == "" {
		png, warned, err := a.screencap(ctx, id, "")
		if err != nil {
			return ScreenshotResult{}, err
		}
		if !warned {
			return ScreenshotResult{PNG: png}, nil
		}
		// Several displays, and screencap took "the first display found",
		// which it does not promise is the one in use: capture the active
		// one by id.
	}
	displays, err := a.displays(ctx, id)
	if err != nil {
		return ScreenshotResult{}, err
	}
	var chosen androidDisplay
	found := false
	if display == "" {
		chosen, found = activeAndroidDisplay(displays)
	} else {
		for _, d := range displays {
			if d.ID == display || d.physical == display {
				chosen, found = d, true
				break
			}
		}
	}
	if !found {
		var ids []string
		for _, d := range displays {
			ids = append(ids, d.ID)
		}
		return ScreenshotResult{}, fmt.Errorf("no display %q on %s; displays: %s", display, id, strings.Join(ids, ", "))
	}
	png, _, err := a.screencap(ctx, id, chosen.physical)
	if err != nil {
		return ScreenshotResult{}, err
	}
	res := ScreenshotResult{PNG: png, Display: chosen.ID}
	if len(displays) > 1 {
		res.Displays = publicDisplays(displays)
	}
	return res, nil
}

// screencap captures a display (the default one when physical is empty).
// warned reports that screencap complained it had to choose between
// several displays; with `adb shell` the complaint goes to stderr, with
// exec-out it precedes the image.
func (a *AndroidAdapter) screencap(ctx context.Context, id, physical string) (png []byte, warned bool, err error) {
	args := []string{"-s", id, "shell", "screencap", "-p"}
	if physical != "" {
		args = append(args, "-d", physical)
	}
	out, stderr, err := readAdb(ctx, args...)
	combined := string(stderr) + " " + string(out[:min(len(out), 512)])
	if isAndroidDeviceNotConnected(combined) {
		return nil, false, fmt.Errorf("device not connected: %s", id)
	}
	if err != nil {
		return nil, false, fmt.Errorf("adb screencap: %w\n%s", err, truncate(string(stderr), 200))
	}
	if len(out) == 0 {
		return nil, false, errors.New("adb screencap returned empty output")
	}
	warned = strings.Contains(combined, screencapWarning)
	if i := bytes.Index(out[:min(len(out), 4096)], pngSignature); i > 0 {
		out = out[i:]
	}
	if physical != "" && !bytes.HasPrefix(out, pngSignature) {
		return nil, false, fmt.Errorf("adb screencap -d %s did not return a PNG: %s", physical, truncate(string(out[:min(len(out), 200)]), 200))
	}
	return out, warned, nil
}
