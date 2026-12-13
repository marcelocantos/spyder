// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package wedge

import (
	"bufio"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Tunables for the wedge monitor. Declared as vars (not consts) so
// tests can shorten them for fast lifecycle assertions.
var (
	// pollInterval bounds detection latency in the polling-only path
	// (when log-tail is unavailable or its predicate breaks across
	// macOS versions). 30s is a useful upper bound — wedges have
	// historically been undetected for hours; 30s is a dramatic
	// improvement and adds no meaningful load (two cheap process/
	// library calls per cycle).
	pollInterval = 30 * time.Second

	// debounceDelay coalesces concurrent `MuxReceivedUSBData device
	// disconnected` events into a single parity check. When multiple
	// devices renegotiate on a display-wake transition, log-tail can
	// see several disconnect lines within a few hundred ms; doing one
	// parity check at the end is sufficient and avoids racing the
	// kernel's USB re-enumeration.
	debounceDelay = 5 * time.Second

	// confirmWindow is how long iousb > usbmux must persist before the
	// monitor may kill usbmuxd. Unplugging one device leaves IOKit and
	// usbmuxd disagreeing for a few seconds; killing usbmuxd then tears
	// down the tunnel and XCTest session of every other plugged-in iOS
	// device (2026-11-17, -18 and -23).
	// (🎯T233)
	confirmWindow = 25 * time.Second
)

// Injectable seams for testing reconcile's episode logic without shelling
// out (ioreg / go-ios / sudo). Production wires them to the real functions.
var (
	isWedgedFn = IsWedged
	captureFn  = Capture
	recoverFn  = AttemptRecovery
	// missingFn names devices CoreDevice has connected that usbmux has
	// lost: the corroboration a kill needs beyond a count mismatch.
	missingFn = missingFromUsbmux
	nowFn     = time.Now
)

// recentLogLines holds recent usbmuxd/tunnel log lines for 🎯T99.4 classification.
// Protected by logMu; bounded ring.
var (
	logMu          sync.Mutex
	recentLogLines []string
	maxRecentLogs  = 64
)

// NoteLogLine records a line for ClassifyTunnelStartWedge (tests + log tail).
func NoteLogLine(line string) {
	logMu.Lock()
	defer logMu.Unlock()
	recentLogLines = append(recentLogLines, line)
	if len(recentLogLines) > maxRecentLogs {
		recentLogLines = recentLogLines[len(recentLogLines)-maxRecentLogs:]
	}
}

// RecentLogLines returns a copy of the ring (tests).
func RecentLogLines() []string {
	logMu.Lock()
	defer logMu.Unlock()
	out := make([]string, len(recentLogLines))
	copy(out, recentLogLines)
	return out
}

// clearRecentLogs resets the ring (tests).
func clearRecentLogs() {
	logMu.Lock()
	defer logMu.Unlock()
	recentLogLines = nil
}

// wedgeState tracks the monitor's view of the current wedge episode so
// auto-recovery fires at most once per episode (🎯T72.5).
type wedgeState struct {
	// inEpisode is true while the system is continuously wedged. It resets
	// when a parity check comes back healthy, opening a fresh episode for
	// the next wedge.
	inEpisode bool
	// attempted is true once auto-recovery has fired in the current episode.
	attempted bool
	// since is when the current count mismatch was first seen.
	since time.Time
}

// RunMonitor blocks until ctx is cancelled, running the wedge
// detection loop. Two trigger sources funnel into a single
// reconciliation step:
//
//   - 30s polling timer (catches wedges from any path)
//   - log-stream tail of usbmuxd for `MuxReceivedUSBData device
//     disconnected` (catches the known phantom-disconnect path
//     within a few seconds of trigger)
//
// On wedge detection the monitor always writes a snapshot via Capture.
// Auto-recovery (killusbmuxd) fires at most ONCE per wedge episode — the
// first detection of a continuous wedge — and then gives up until the
// system recovers and wedges again. The old behaviour (one kill every 2
// minutes for as long as the wedge persisted) was actively harmful when
// the wedge is device-side: the kills did nothing but churn usbmuxd. A
// deliberate retry is now an explicit operator action (`spyder doctor
// --fix`). (🎯T72.5.)
//
// The function performs an immediate parity check at startup before
// the first timer tick — handles the case where the daemon starts
// into an already-wedged system.
//
// (🎯T68.2.)
func RunMonitor(ctx context.Context) {
	// An alternate socket (a test stub or remote provider) has a different
	// device census. Comparing it to host IOKit can restart a healthy host
	// usbmuxd. Skip both the comparison and host log-tail management.
	if socket := os.Getenv("USBMUXD_SOCKET_ADDRESS"); socket != "" && socket != "/var/run/usbmuxd" {
		slog.Info("wedge: alternate usbmux socket, host monitor disabled")
		return
	}
	triggers := make(chan string, 8)

	// Join the trigger goroutines before returning: both read package
	// tunables (pollInterval, debounceDelay) and the recentLogLines ring
	// without synchronization against the caller, so a caller that
	// mutates them right after RunMonitor returns (tests restoring
	// saved values) can otherwise race a trigger goroutine that hasn't
	// finished unwinding yet (observed under -race -parallel load).
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pollTrigger(ctx, triggers) }()
	go func() { defer wg.Done(); logTailTrigger(ctx, triggers) }()
	defer wg.Wait()

	var st wedgeState

	// A mismatch not yet confirmed is checked again once confirmWindow
	// has passed, rather than waiting for the next poll.
	confirm := time.NewTimer(time.Hour)
	confirm.Stop()
	defer confirm.Stop()
	check := func(src string) {
		reconcile(ctx, src, &st)
		if st.inEpisode && !st.attempted && !st.since.IsZero() {
			confirm.Reset(max(confirmWindow-nowFn().Sub(st.since), 0) + time.Second)
		}
	}

	// Immediate startup check.
	check("startup")

	for {
		select {
		case <-ctx.Done():
			return
		case src := <-triggers:
			check(src)
		case <-confirm.C:
			check("confirm")
		}
	}
}

// reconcile runs one parity check and, on a wedge, always writes a
// snapshot; it fires auto-recovery only on the rising edge of a wedge
// episode (st tracks that). Failures of the parity check itself (ioreg /
// ListDevices error) are logged but do not stop the monitor.
//
// Also classifies the tunnel-start / broken-pipe class from recent log
// lines (🎯T99.4): detect → once-per-episode AttemptRecovery → needs_attention
// (log) if still wedged next cycle.
func reconcile(ctx context.Context, source string, st *wedgeState) {
	// 🎯T99.4: pure log classifier (broken-pipe / tunnel-start-loop).
	if tunnelWedge, detail := ClassifyTunnelStartWedge(RecentLogLines()); tunnelWedge {
		newEp := !st.inEpisode
		st.inEpisode = true
		slog.Warn("wedge: tunnel-start class detected",
			"source", source, "detail", detail, "new_episode", newEp)
		captureFn("", "wedge.monitor.tunnel-start."+source)
		RecordDoctorFinding(true, "tunnel_start:"+detail)
		if newEp && !st.attempted {
			st.attempted = true
			// Ladder step 1: killusbmuxd once (rebuild daemon-side usbmux).
			if err := recoverFn(ctx); err != nil {
				slog.Error("wedge: tunnel-start recovery failed",
					"error", err.Error(), "detail", detail)
			} else {
				slog.Info("wedge: tunnel-start recovery attempted (killusbmuxd)",
					"detail", detail)
			}
			return
		}
		// Already attempted this episode → needs_attention (operator action).
		slog.Error("wedge: tunnel-start class needs_attention — recovery already tried; "+
			"run `spyder doctor --fix` or unplug/replug; daemon self-restart if connections stay stale",
			"source", source, "detail", detail)
		return
	}

	wedged, iousb, usbmux, err := isWedgedFn()
	if err != nil {
		slog.Error("wedge: parity check failed",
			"source", source, "error", err.Error())
		return
	}
	if !wedged {
		if st.inEpisode {
			slog.Info("wedge: cleared", "source", source, "iousb", iousb, "usbmux", usbmux)
			RecordDoctorFinding(false, "cleared")
		} else {
			slog.Debug("wedge: parity check ok",
				"source", source, "iousb", iousb, "usbmux", usbmux)
		}
		st.inEpisode = false
		st.attempted = false
		st.since = time.Time{}
		return
	}

	newEpisode := !st.inEpisode
	st.inEpisode = true
	if newEpisode || st.since.IsZero() {
		st.since = nowFn()
	}
	slog.Warn("wedge: count mismatch",
		"source", source, "iousb", iousb, "usbmux", usbmux, "new_episode", newEpisode,
		"for", nowFn().Sub(st.since).Round(time.Second))

	if st.attempted {
		captureFn("", "wedge.monitor."+source)
		slog.Info("wedge: auto-recovery already attempted this episode; not retrying "+
			"(kill-usbmuxd churn disabled — run `spyder doctor --fix` to retry, or unplug+replug the device)",
			"source", source)
		return
	}
	// A single device detaching (or being unplugged) shows the same
	// counts for a few seconds. Kill usbmuxd only for a mismatch that
	// persists and names a device usbmux has lost.
	if held := nowFn().Sub(st.since); held < confirmWindow {
		slog.Info("wedge: mismatch not yet confirmed; rechecking before any recovery",
			"source", source, "held", held.Round(time.Second), "confirm_window", confirmWindow)
		return
	}
	missing, err := missingFn()
	if err != nil {
		slog.Warn("wedge: cannot corroborate mismatch; not killing usbmuxd",
			"source", source, "error", err.Error())
		return
	}
	if len(missing) == 0 {
		slog.Info("wedge: persistent count mismatch but no connected device is missing from usbmux; not killing usbmuxd",
			"source", source, "iousb", iousb, "usbmux", usbmux)
		return
	}
	slog.Warn("wedge: confirmed", "source", source, "missing_from_usbmux", missing)
	RecordDoctorFinding(true, "parity_wedge")
	captureFn("", "wedge.monitor."+source)
	st.attempted = true
	_ = recoverFn(ctx)
}

// pollTrigger fires a "poll" trigger every pollInterval until ctx
// cancels. Drops triggers silently if the reconciler is already
// backlogged (the buffer is enough to absorb bursts; sustained
// backlog means the reconciler itself is wedged, in which case
// adding more work won't help).
func pollTrigger(ctx context.Context, triggers chan<- string) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			select {
			case triggers <- "poll":
			default:
			}
		}
	}
}

// logTailArgv is the log-tail command. reapOrphanedLogTails matches
// leftovers by this exact argv, so keep the two in one place.
var logTailArgv = []string{"log", "stream",
	"--process", "usbmuxd",
	"--info",
	"--predicate", `eventMessage CONTAINS "MuxReceivedUSBData device disconnected" OR eventMessage CONTAINS "broken pipe" OR eventMessage CONTAINS "failed to start tunnel"`,
	"--style", "compact",
}

// listProcessesFn returns `ps -x -o pid=,ppid=,command=` for this user.
// Injectable for tests.
var listProcessesFn = func() ([]byte, error) {
	return exec.Command("ps", "-x", "-o", "pid=,ppid=,command=").Output()
}

// killProcessFn terminates pid. Injectable for tests.
var killProcessFn = func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }

// reapOrphanedLogTails stops log-tail children left by a daemon that died
// without shutting down (a crash or a 🎯T99.3 self-restart). macOS has no
// parent-death signal, and `log stream` only notices its reader is gone when
// it next writes a matching line, which can be days. A leftover is this
// user's process with the exact logTailArgv whose parent is launchd (pid 1);
// a tail that belongs to another live daemon (a tree build on another port)
// still has that daemon as its parent and is left alone.
func reapOrphanedLogTails() {
	out, err := listProcessesFn()
	if err != nil {
		slog.Warn("wedge: cannot list processes to reap old log-tails", "error", err.Error())
		return
	}
	for _, pid := range orphanedLogTails(string(out)) {
		if err := killProcessFn(pid); err != nil {
			slog.Warn("wedge: could not stop orphaned log-tail", "pid", pid, "error", err.Error())
			continue
		}
		slog.Info("wedge: stopped orphaned log-tail from a previous daemon", "pid", pid)
	}
}

// launchdPID is the parent of a process whose own parent has exited.
const launchdPID = 1

// orphanedLogTails parses `ps -o pid=,ppid=,command=` output and returns the
// pids of orphaned log-tails. ps prints the command with its arguments
// joined by spaces, so the match is on that joined form.
func orphanedLogTails(ps string) []int {
	want := strings.Join(logTailArgv[1:], " ")
	var pids []int
	for _, line := range strings.Split(ps, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || ppid != launchdPID {
			continue
		}
		rest := strings.TrimSpace(line)
		rest = strings.TrimSpace(strings.TrimPrefix(rest, fields[0]))
		rest = strings.TrimSpace(strings.TrimPrefix(rest, fields[1]))
		exe, args, ok := strings.Cut(rest, " ")
		if !ok || filepath.Base(exe) != logTailArgv[0] || args != want {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// logTailTrigger runs `log stream --process usbmuxd` filtered for
// disconnect + broken-pipe / tunnel-start failure lines (🎯T99.4).
// Each line is noted for ClassifyTunnelStartWedge and schedules a
// debounced reconcile trigger.
//
// Best-effort: if the subprocess fails to start or exits unexpectedly,
// the function returns silently. The polling timer is the safety net.
func logTailTrigger(ctx context.Context, triggers chan<- string) {
	reapOrphanedLogTails()
	cmd := exec.CommandContext(ctx, logTailArgv[0], logTailArgv[1:]...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		slog.Error("wedge: log-tail stdout pipe failed; falling back to polling only",
			"error", err.Error())
		return
	}
	if err := cmd.Start(); err != nil {
		slog.Error("wedge: log-tail subprocess start failed; falling back to polling only",
			"error", err.Error())
		return
	}
	slog.Info("wedge: log-tail started", "pid", cmd.Process.Pid)
	defer func() {
		_ = cmd.Wait()
		slog.Info("wedge: log-tail exited")
	}()

	var debounceMu sync.Mutex
	var debounceTimer *time.Timer
	fire := func() {
		select {
		case triggers <- "log-tail":
		default:
		}
	}

	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		NoteLogLine(line)
		debounceMu.Lock()
		if debounceTimer != nil {
			debounceTimer.Stop()
		}
		debounceTimer = time.AfterFunc(debounceDelay, fire)
		debounceMu.Unlock()
	}
	if err := scanner.Err(); err != nil {
		slog.Error("wedge: log-tail read failed", "error", err.Error())
	}
}
