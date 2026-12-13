// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T111 — Android compositor-side frame stats via dumpsys gfxinfo.
// Pure parsers are unit-tested with fixture text; adb is invoked only
// from MeasureFrameStats.

package device

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
)

// FrameStats is a windowed FPS sample derived from dumpsys gfxinfo.
type FrameStats struct {
	Package      string  `json:"package"`
	WindowSec    float64 `json:"window_sec"`
	TotalFrames  int     `json:"total_frames"`
	JankyFrames  int     `json:"janky_frames,omitempty"`
	JankyPercent float64 `json:"janky_percent,omitempty"`
	FPS          float64 `json:"fps"`
	Source       string  `json:"source"` // "gfxinfo"
	RawExcerpt   string  `json:"raw_excerpt,omitempty"`
}

// androidAdbHook runs `adb <args...>` under ctx. Tests replace androidAdb.
type androidAdbHook func(ctx context.Context, args ...string) (stdout, stderr []byte, err error)

// Only the test hook can replace the transport. Production has no
// raw adb runner: the OS call is a method on an authorised command.
var androidAdb androidAdbHook

type adbCommand struct {
	command
	cmd            *exec.Cmd
	stdout, stderr bytes.Buffer
}

// Probes and actions share the request's route. A read is not evidence
// of user intent: it may be the readiness check for a later USB write.
func androidSelector(ctx context.Context, id string) []string {
	if interactive(ctx) {
		return adbserver.Select(ctx, id)
	}
	return []string{"-s", id}
}

// Resolve adb and assemble its argument vector before observing activity.
func newAdbCommand(c command, args []string) *adbCommand {
	// Keep the policy, reservation and ledger keyed by hardware serial.
	// Only the final interactive adb selector changes. Unattended work
	// must never follow a network address or a recyclable transport id.
	if len(args) >= 3 && args[0] == "-s" {
		args = append(androidSelector(c.ctx, args[1]), args[2:]...)
	}
	a := &adbCommand{command: c, cmd: exec.CommandContext(c.ctx, "adb", args...)}
	a.cmd.Stdout, a.cmd.Stderr = &a.stdout, &a.stderr
	a.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	a.cmd.WaitDelay = 2 * time.Second
	return a
}
func (c *adbCommand) send(p *permit) ([]byte, []byte, error) {
	if err := c.consume(p); err != nil {
		return nil, nil, err
	}
	if androidAdb != nil {
		return androidAdb(c.ctx, c.cmd.Args[1:]...)
	}
	err := c.cmd.Run()
	return c.stdout.Bytes(), c.stderr.Bytes(), err
}

func androidAdbBG(args ...string) (stdout, stderr []byte, err error) {
	return adbProbe(manualRequest(), args...)
}

// SetAndroidAdbForTest replaces adb invocation for the duration of a test.
func SetAndroidAdbForTest(hook androidAdbHook) func() {
	prev := androidAdb
	androidAdb = hook
	return func() { androidAdb = prev }
}

// androidSleepUntil sleeps until d elapses or ctx is cancelled.
// Tests replace it to avoid real waits.
var androidSleepUntil = func(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

var (
	reTotalFrames = regexp.MustCompile(`(?m)^Total frames rendered:\s*(\d+)`)
	reJankyFrames = regexp.MustCompile(`(?m)^Janky frames:\s*(\d+)\s*\(([\d.]+)%\)`)
	// Older/alternate wording.
	reJankyAlt = regexp.MustCompile(`(?m)^Janky frames:\s*(\d+)`)
)

// ParseGfxInfo extracts frame totals from dumpsys gfxinfo output.
// FPS is not computed here — it needs the measurement window length.
func ParseGfxInfo(out string) (total, janky int, jankyPct float64, err error) {
	m := reTotalFrames.FindStringSubmatch(out)
	if m == nil {
		return 0, 0, 0, errors.New("gfxinfo: no 'Total frames rendered' line")
	}
	total, err = strconv.Atoi(m[1])
	if err != nil {
		return 0, 0, 0, fmt.Errorf("gfxinfo: total frames: %w", err)
	}
	if jm := reJankyFrames.FindStringSubmatch(out); jm != nil {
		janky, _ = strconv.Atoi(jm[1])
		jankyPct, _ = strconv.ParseFloat(jm[2], 64)
	} else if jm := reJankyAlt.FindStringSubmatch(out); jm != nil {
		janky, _ = strconv.Atoi(jm[1])
	}
	return total, janky, jankyPct, nil
}

// MeasureFrameStats resets gfxinfo for package, waits window, dumps again,
// and returns FPS = total_frames / window_sec (compositor/UI rendering stats).
//
// ctx cancels the wait window (and should match the MCP dispatch deadline
// for long window_sec values). packageName is the Android package (bundle id).
func (a *AndroidAdapter) MeasureFrameStats(ctx context.Context, id, packageName string, window time.Duration) (FrameStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if id == "" {
		return FrameStats{}, errors.New("device identifier is empty")
	}
	if packageName == "" {
		return FrameStats{}, errors.New("package is required")
	}
	if window <= 0 {
		return FrameStats{}, errors.New("window must be positive")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return FrameStats{}, fmt.Errorf("adb not found in PATH: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return FrameStats{}, err
	}

	// Reset counters so the window is clean.
	if _, stderr, err := mutatingAdb(ctx, "FPS reset", "-s", id, "shell", "dumpsys", "gfxinfo", packageName, "reset"); err != nil {
		msg := string(stderr)
		if isAndroidDeviceNotConnected(msg) {
			return FrameStats{}, fmt.Errorf("device not connected: %s", id)
		}
		return FrameStats{}, fmt.Errorf("gfxinfo reset: %w\n%s", err, truncate(msg, 200))
	}

	if err := androidSleepUntil(ctx, window); err != nil {
		return FrameStats{}, fmt.Errorf("gfxinfo window wait: %w", err)
	}

	out, stderr, err := adbProbe(ctx, "-s", id, "shell", "dumpsys", "gfxinfo", packageName)
	if err != nil {
		msg := string(stderr)
		if isAndroidDeviceNotConnected(msg) {
			return FrameStats{}, fmt.Errorf("device not connected: %s", id)
		}
		return FrameStats{}, fmt.Errorf("gfxinfo dump: %w\n%s", err, truncate(msg, 200))
	}
	text := string(out)
	total, janky, jankyPct, err := ParseGfxInfo(text)
	if err != nil {
		// Include a short excerpt so agents can diagnose package mismatch.
		excerpt := text
		if len(excerpt) > 400 {
			excerpt = excerpt[:400]
		}
		return FrameStats{}, fmt.Errorf("%w\nexcerpt:\n%s", err, excerpt)
	}
	sec := window.Seconds()
	fps := 0.0
	if sec > 0 {
		fps = float64(total) / sec
	}
	excerpt := firstGfxLines(text, 12)
	return FrameStats{
		Package:      packageName,
		WindowSec:    sec,
		TotalFrames:  total,
		JankyFrames:  janky,
		JankyPercent: jankyPct,
		FPS:          fps,
		Source:       "gfxinfo",
		RawExcerpt:   excerpt,
	}, nil
}

func firstGfxLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
