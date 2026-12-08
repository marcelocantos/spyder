// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// Simulator displays and posture (🎯T296). The iPhone Duo simulator has two
// screens, and `simctl io screenshot` refuses to pick one ("Cannot choose
// between 2 displays"), listing them as `--display=<id>  <name> <w>x<h>`.
// Simulator offers no fold control: `simctl io screenConfig` only powers a
// screen on or off, which iOS does not treat as a posture change.

// simPrimaryDisplay is simctl's name for a device's primary screen.
const simPrimaryDisplay = "primary"

var simDisplayLineRe = regexp.MustCompile(`--display=(\S+)\s+(.*?)\s+(\d+)x(\d+)\s*$`)

// parseSimDisplays reads the display list simctl prints when it cannot
// choose a display.
func parseSimDisplays(msg string) []Display {
	var displays []Display
	for line := range strings.SplitSeq(msg, "\n") {
		m := simDisplayLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		w, _ := strconv.Atoi(m[3])
		h, _ := strconv.Atoi(m[4])
		displays = append(displays, Display{ID: m[1], Name: m[2], Width: w, Height: h, On: true})
	}
	return displays
}

func simScreenshot(ctx context.Context, id, display string) ([]byte, error) {
	tmp, err := os.CreateTemp("", "spyder-simshot-*.png")
	if err != nil {
		return nil, fmt.Errorf("simctl screenshot: create temp: %w", err)
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	args := []string{"io", id, "screenshot"}
	if display != "" {
		args = append(args, "--display="+display)
	}
	if _, err := runSimctl(ctx, append(args, tmp.Name())...); err != nil {
		return nil, err
	}
	return os.ReadFile(tmp.Name())
}

// ScreenshotDisplay captures one simulator screen. With no display it
// captures the only screen, or the primary one on a device with several.
func (a *SimulatorAdapter) ScreenshotDisplay(ctx context.Context, id, display string) (ScreenshotResult, error) {
	ctx, cancel := context.WithTimeout(ctx, simctlTimeout)
	defer cancel()
	png, err := simScreenshot(ctx, id, display)
	if err == nil {
		return ScreenshotResult{PNG: png, Display: display}, nil
	}
	if display != "" || !strings.Contains(err.Error(), "Cannot choose between") {
		return ScreenshotResult{}, err
	}
	// runSimctl truncates stderr; ask for the full list.
	displays := a.displays(ctx, id)
	png, err2 := simScreenshot(ctx, id, simPrimaryDisplay)
	if err2 != nil {
		return ScreenshotResult{}, fmt.Errorf("%v (and the primary display: %v)", err, err2)
	}
	res := ScreenshotResult{PNG: png, Display: simPrimaryDisplay, Displays: displays}
	for _, d := range displays {
		if strings.Contains(d.Name, "(primary)") {
			res.Display = d.ID
		}
	}
	return res, nil
}

// displays lists a simulator's screens when it has more than one.
func (a *SimulatorAdapter) displays(ctx context.Context, id string) []Display {
	out, _ := simctlCombined(ctx, "io", id, "screenshot", os.DevNull)
	return parseSimDisplays(out)
}

func simctlCombined(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "xcrun", append([]string{"simctl"}, args...)...).CombinedOutput()
	return string(out), err
}

// Posture reports no posture: Simulator exposes none.
func (a *SimulatorAdapter) Posture(ctx context.Context, id string) (PostureStatus, error) {
	return PostureStatus{Displays: a.displays(ctx, id)}, nil
}

// SetPosture fails closed: Simulator has no fold control.
func (a *SimulatorAdapter) SetPosture(ctx context.Context, id, posture string) (PostureStatus, error) {
	if _, err := NormalizePosture(posture); err != nil {
		return PostureStatus{}, err
	}
	st, _ := a.Posture(ctx, id)
	return st, fmt.Errorf("the iOS Simulator has no fold or posture control (simctl io screenConfig only powers a screen on or off, and iOS does not treat that as a fold); on a multi-display simulator such as the iPhone Duo, capture each screen with screenshot display=<id>")
}
