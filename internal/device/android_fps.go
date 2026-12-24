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
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/inventory"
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
	// Set for a command rewritten for a Wi-Fi route (🎯T322).
	route  *adbserver.Route
	stdin  string // local file fed to a guarded write
	around bool   // prove identity before and after (adb reverse)
	err    error  // the command could not be guarded; never sent
	serial string // the hardware id the command names
}

// Probes and actions share the request's route. A read is not evidence
// of user intent: it may be the readiness check for a later USB write.
func androidSelector(ctx context.Context, id string) []string {
	if interactive(ctx) {
		return adbserver.Select(ctx, id)
	}
	return []string{"-s", id}
}

// unattendedRoute is replaceable in tests.
var unattendedRoute = adbserver.UnattendedRoute

// Resolve adb and assemble its argument vector before observing activity.
func newAdbCommand(c command, args []string) *adbCommand {
	a := &adbCommand{command: c}
	// Keep the policy, reservation and ledger keyed by hardware serial.
	// Only the final adb selector changes. Unattended work never follows
	// a network address or a recyclable transport id on the strength of
	// an earlier check: over Wi-Fi each command carries its own guard.
	if len(args) >= 3 && args[0] == "-s" {
		a.serial = args[1]
		switch {
		case interactive(c.ctx):
			args = append(androidSelector(c.ctx, args[1]), args[2:]...)
		case WirelessAllowed(c.ctx) && inventory.StableAndroidID(args[1]):
			route := unattendedRoute(c.ctx, args[1])
			if route.Wireless {
				w, err := route.Wrap(args[2:])
				if err != nil {
					a.err = fmt.Errorf("%s on %s over Wi-Fi: %w", c.operation, args[1], err)
				}
				args, a.stdin, a.route = w.Args, w.Stdin, &route
				a.around = w.ProveAround
			}
		}
	}
	a.cmd = exec.CommandContext(c.ctx, "adb", args...)
	a.cmd.Stdout, a.cmd.Stderr = &a.stdout, &a.stderr
	a.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	a.cmd.WaitDelay = 2 * time.Second
	return a
}

func (c *adbCommand) send(p *permit) (stdout, stderr []byte, err error) {
	if policy := currentPolicy(c.ctx); policy != nil {
		defer func() {
			if errors.Is(err, adbserver.ErrIdentity) {
				policy.identityFailed.Store(true)
			}
		}()
	}
	if err := c.consume(p); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errNotSubmitted, err)
	}
	if c.err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errNotSubmitted, c.err)
	}
	if c.around && !c.route.Prove(c.ctx) {
		return nil, nil, fmt.Errorf("%w: %w", errNotSubmitted, c.identityErr())
	}
	if androidAdb != nil {
		stdout, stderr, err = androidAdb(c.ctx, c.cmd.Args[1:]...)
	} else if c.around {
		// Pin the server connection before the final proof. A restarted
		// server cannot inherit this socket, even if it recycles -t N.
		stdout, err = c.route.Reverse(c.ctx, c.cmd.Args[4:])
	} else {
		if c.stdin != "" {
			f, ferr := os.Open(c.stdin)
			if ferr != nil {
				return nil, nil, fmt.Errorf("%w: %w", errNotSubmitted, ferr)
			}
			defer f.Close()
			c.cmd.Stdin = f
		}
		if err = c.cmd.Start(); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", errNotSubmitted, err)
		}
		err = c.cmd.Wait()
		stdout, stderr = c.stdout.Bytes(), c.stderr.Bytes()
	}
	if err != nil && c.route != nil && !c.around && adbserver.Mismatched(stdout, stderr) {
		return stdout, stderr, fmt.Errorf("%w: %w", errNotSubmitted, c.identityErr())
	}
	if c.around && !c.route.Prove(c.ctx) {
		// A failed proof confers no right to undo anything. A failed
		// --no-rebind may even name somebody else's listener.
		return stdout, stderr, fmt.Errorf("%s on %s: reverse outcome unknown after identity check failed: %w", c.operation, c.serial, errors.Join(adbserver.ErrIdentity, err, c.ctx.Err()))
	}
	if err != nil && errors.Is(c.ctx.Err(), context.DeadlineExceeded) {
		adbserver.NoAnswer(c.cmd.Args[1:]...)
	}
	if c.ctx.Err() != nil && (err != nil || c.operation == "probe") {
		err = errors.Join(err, c.ctx.Err())
	}
	return stdout, stderr, err
}

func (c *adbCommand) identityErr() error {
	return fmt.Errorf("%s on %s: %w", c.operation, c.serial, adbserver.ErrIdentity)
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
	if err := checkPackage(packageName); err != nil {
		return FrameStats{}, err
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
