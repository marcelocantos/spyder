// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/network"
)

// AndroidAdapter talks to Android devices via adb.
type AndroidAdapter struct {
	mu    sync.Mutex
	cache map[string]cachedState
	// logcatBin overrides the adb binary used by LogRange and LogStream.
	// Empty means "adb". Tests point it at a fixture reader so cancellation
	// can reap that process without a device.
	logcatBin string
}

func (a *AndroidAdapter) logcatCommand() string {
	if a != nil && a.logcatBin != "" {
		return a.logcatBin
	}
	return "adb"
}

// NewAndroidAdapter returns a new Android adapter.
func NewAndroidAdapter() *AndroidAdapter {
	return &AndroidAdapter{cache: map[string]cachedState{}}
}

// List returns connected Android devices via `adb devices -l`. Each device
// is queried for its model and OS version via `getprop`. Unauthorized or
// offline devices are included but their Model/OS may be empty.
func (a *AndroidAdapter) List() ([]Info, error) {
	return a.list(false, nil)
}

// ListUnread is List, except that the model and OS of a device unread
// names are not read from it: they are listed, with what adb already
// says, for a caller that is going to leave those devices out anyway.
func (a *AndroidAdapter) ListUnread(unread func(id string) bool) ([]Info, error) {
	return a.list(false, unread)
}

// ListWired skips Wi-Fi before identity verification or property reads.
// Background maintenance has no work for those transports.
func (a *AndroidAdapter) ListWired() ([]Info, error) { return a.list(true, nil) }

func (a *AndroidAdapter) list(wiredOnly bool, unread func(id string) bool) ([]Info, error) {
	if _, err := exec.LookPath("adb"); err != nil {
		return nil, nil // adb not installed → treat as "no Android devices"
	}
	rows, err := adbserver.Census(context.Background(), "adb")
	if err != nil {
		return nil, fmt.Errorf("adb devices: %w", err)
	}
	inv := inventory.New()
	// Choose one attachment per hardware id before fetching model/OS.
	// A working wireless route beats an offline USB row, but never live USB.
	chosen := map[string]adbserver.Transport{}
	var ids []string
	for _, t := range rows {
		if wiredOnly && t.Wireless() {
			continue
		}
		id := t.Serial(context.Background(), inv)
		if id == "" {
			continue // never publish an unverified or stale network address
		}
		old, ok := chosen[id]
		if !ok {
			ids = append(ids, id)
		}
		if !ok || (t.Online && (!old.Online || !t.Wireless())) {
			chosen[id] = t
		}
	}
	var devices []Info
	for _, id := range ids {
		t := chosen[id]
		info := Info{UUID: id, Platform: "android", Name: id, Model: t.Model, WirelessADB: t.Wireless()}
		if t.Online && (unread == nil || !unread(id)) {
			if m := getprop(t, "ro.product.model"); m != "" {
				info.Model = m
			}
			if v := getprop(t, "ro.build.version.release"); v != "" {
				info.OS = "Android " + v
			}
		}
		devices = append(devices, info)
	}
	return devices, nil
}

func getprop(t adbserver.Transport, key string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "adb", append(t.Selector(), "shell", "getprop", key)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// State reports Android device state via adb dumpsys. Battery level,
// charging status, and foreground app come from `dumpsys battery` and
// `dumpsys activity activities`. Results are cached per-device for
// stateTTL (shared with the iOS adapter).
func (a *AndroidAdapter) State(id string) (State, error) {
	return a.StateContext(manualRequest(), id)
}

// StateContext keeps automatic battery samples on their own route.
// A cached interactive reading may have come from wireless debugging.
func (a *AndroidAdapter) StateContext(ctx context.Context, id string) (State, error) {
	if id == "" {
		return State{}, errors.New("device identifier is empty")
	}

	a.mu.Lock()
	if c, ok := a.cache[id]; ok && interactive(ctx) && time.Since(c.at) < stateTTL {
		s := c.state
		a.mu.Unlock()
		return s, nil
	}
	a.mu.Unlock()

	if _, err := exec.LookPath("adb"); err != nil {
		return State{}, fmt.Errorf("adb not found in PATH: %w", err)
	}

	var state State
	var power Power

	battOut, battStderr, battErr := adbProbe(ctx, "-s", id, "shell", "dumpsys", "battery")
	combined := string(battStderr) + " " + string(battOut)
	if isAndroidDeviceNotConnected(combined) {
		return State{}, fmt.Errorf("device not connected: %s", id)
	}
	if battErr != nil {
		state.Notes = append(state.Notes, fmt.Sprintf("battery data unavailable: %s", truncate(string(battStderr), 160)))
	} else if parsed, err := parseAndroidBattery(battOut); err != nil {
		state.Notes = append(state.Notes, fmt.Sprintf("battery parse error: %v", err))
	} else {
		state.BatteryLevel = &parsed.Level
		state.Charging = &parsed.Charging
		if len(parsed.Extra) > 0 {
			state.Battery = parsed.Extra
		}
		power = androidPowerFromBattery(parsed.Extra)
	}

	if out, stderr, err := adbProbe(ctx, "-s", id, "shell", androidPowerScript); err != nil && len(out) == 0 {
		state.Notes = append(state.Notes, fmt.Sprintf("lock and screen state unavailable: %s", truncate(string(stderr), 160)))
	} else {
		parseAndroidPowerLock(string(out), &power)
	}
	power.Classify()
	state.Power = &power

	if fg, err := androidForegroundApp(ctx, id); err != nil {
		state.Notes = append(state.Notes, fmt.Sprintf("foreground app unavailable: %v", err))
	} else {
		state.ForegroundApp = fg
	}

	// A foldable reports its posture and displays (🎯T296). Devices
	// without the device_state service, or with no fold states, add
	// nothing.
	if pst, err := a.Posture(ctx, id); err == nil && pst.Foldable {
		state.Posture = &pst
	}

	state.Notes = append(state.Notes, "thermal state not yet wired on Android")

	a.mu.Lock()
	if interactive(ctx) {
		a.cache[id] = cachedState{state: state, at: time.Now()}
	}
	a.mu.Unlock()

	return state, nil
}

// androidBattery is the parsed `dumpsys battery` snapshot.
type androidBattery struct {
	Level    int
	Charging bool
	Extra    map[string]any
}

// parseAndroidBattery extracts level, charging, and every other
// key:value line from `dumpsys battery`. Charging is true when any of
// AC/USB/Wireless/Dock is powered. Extra keeps vendor keys as-is.
func parseAndroidBattery(data []byte) (androidBattery, error) {
	out := androidBattery{Extra: map[string]any{}}
	levelFound := false
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		parsed := parseBatteryScalar(v)
		out.Extra[k] = parsed
		switch k {
		case "level":
			if n, ok := parsed.(int); ok {
				out.Level = n
				levelFound = true
			}
		case "AC powered", "USB powered", "Wireless powered", "Dock powered":
			if parsed == true {
				out.Charging = true
			}
		}
	}
	if !levelFound {
		return androidBattery{}, errors.New("no 'level' field in dumpsys battery output")
	}
	return out, nil
}

func parseBatteryScalar(v string) any {
	switch v {
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.Atoi(v); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return v
}

// androidForegroundApp returns the foreground activity's package id
// parsed from `dumpsys activity activities`.
var fgActivityRE = regexp.MustCompile(`ActivityRecord\{[^}]*\s([a-zA-Z0-9_.]+)/[^}]+\}`)

func androidForegroundApp(ctx context.Context, id string) (string, error) {
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", "dumpsys", "activity", "activities")
	if err != nil {
		return "", fmt.Errorf("%s", truncate(string(stderr), 120))
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if !strings.Contains(line, "mFocusedApp=") && !strings.Contains(line, "mResumedActivity") {
			continue
		}
		if m := fgActivityRE.FindStringSubmatch(line); len(m) >= 2 {
			return m[1], nil
		}
	}
	return "", errors.New("no focused or resumed activity found")
}

// isAndroidDeviceNotConnected recognises adb's "not found"/"offline"/
// "unauthorized" error messages from combined stdout+stderr.
func isAndroidDeviceNotConnected(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "device offline") ||
		strings.Contains(l, "device unauthorized") ||
		strings.Contains(l, "no devices/emulators found") ||
		(strings.Contains(l, "device") && strings.Contains(l, "not found"))
}

// ListApps returns third-party packages via `adb shell pm list packages -3`.
// Only bundle ids are populated; per-app names/versions would need a
// dumpsys pass per package and are deferred until a use case lands.
func (a *AndroidAdapter) ListApps(id string) ([]AppInfo, error) {
	if id == "" {
		return nil, errors.New("device identifier is empty")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return nil, fmt.Errorf("adb not found in PATH: %w", err)
	}
	out, stderr, err := androidAdbBG("-s", id, "shell", "pm", "list", "packages", "-3")
	combined := string(stderr) + " " + string(out)
	if isAndroidDeviceNotConnected(combined) {
		return nil, fmt.Errorf("device not connected: %s", id)
	}
	if err != nil {
		return nil, fmt.Errorf("adb pm list packages: %w", err)
	}
	apps := []AppInfo{}
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if pkg, ok := strings.CutPrefix(line, "package:"); ok {
			// On Android the package name *is* the process name used
			// in `logcat`'s process column, so the executable is the
			// bundle id.
			apps = append(apps, AppInfo{BundleID: pkg, Executable: pkg})
		}
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].BundleID < apps[j].BundleID })
	return apps, nil
}

// ResolveExecutable maps an Android bundle id (package name) to the
// process name used in `logcat`. On Android these are identical, so
// the lookup is an identity function gated on the package being
// installed (verified via `adb shell pm list packages`).
func (a *AndroidAdapter) ResolveExecutable(id, bundleID string) (string, bool, error) {
	if id == "" || bundleID == "" {
		return "", false, errors.New("device id and bundle_id are required")
	}
	apps, err := a.ListApps(id)
	if err != nil {
		return "", false, err
	}
	for _, app := range apps {
		if app.BundleID == bundleID {
			return bundleID, true, nil
		}
	}
	return "", false, nil
}

// LaunchApp foregrounds an app. With no env, uses `adb shell monkey -p
// <pkg> -c LAUNCHER 1`. With env (including the SPYDER_APP_CHANNEL
// injected by deploy/launch), uses `am start -n <pkg>/<activity>
// --es KEY VALUE ...` so extras arrive as Intent string extras — the
// app's Java/Kotlin shim is expected to extract them in onCreate() and
// setenv() before native code runs (see agents-guide.md).
//
// Component form (-n) is required: `am start -a MAIN -c LAUNCHER -p
// <pkg>` fails to resolve on modern Android once extras are present
// ("unable to resolve Intent … (has extras)"), which is the common
// deploy_app path because ensureAppChannelEnv always sets env.
func (a *AndroidAdapter) LaunchApp(id, bundleID string, env map[string]string) error {
	return a.LaunchAppContext(manualRequest(), id, bundleID, env)
}

// LaunchAppContext is LaunchApp that ends with ctx.
func (a *AndroidAdapter) LaunchAppContext(ctx context.Context, id, bundleID string, env map[string]string) error {
	return Mutate(ctx, id, "launch", nil, func(ctx context.Context) (Staged, error) { return a.StageLaunch(ctx, id, bundleID, env) })
}

// StageLaunch is a launch's preparation, for Mutate: it resolves the
// app's launcher activity (when extras are passed) under ctx, and
// returns the launch itself, one `am start` or `monkey`, as the commit.
func (a *AndroidAdapter) StageLaunch(ctx context.Context, id, bundleID string, env map[string]string) (Staged, error) {
	if id == "" || bundleID == "" {
		return Staged{}, errors.New("device id and bundle_id are required")
	}
	if err := checkPackage(bundleID); err != nil {
		return Staged{}, err
	}
	for k := range env {
		if !validExtraKey(k) {
			return Staged{}, fmt.Errorf("invalid env name %q: a name is letters, digits, dots and underscores", truncate(k, 80))
		}
	}
	if err := CheckStage(ctx, "launch preparation"); err != nil {
		return Staged{}, err
	}
	var args []string
	if len(env) == 0 {
		// --pct-syskeys 0: monkey aborts (exit 251, "SYS_KEYS has no
		// physical keys") on a device without hardware keys, such as a
		// foldable emulator, unless system-key events are switched off.
		args = []string{"-s", id, "shell", "monkey", "-p", bundleID, "-c", "android.intent.category.LAUNCHER", "--pct-syskeys", "0", "1"}
	} else {
		comp, err := androidLauncherComponent(ctx, id, bundleID)
		if err != nil {
			return Staged{}, err
		}
		args = []string{
			"-s", id, "shell", "am", "start",
			"-a", "android.intent.action.MAIN",
			"-c", "android.intent.category.LAUNCHER",
			"-n", comp,
		}
		args = append(args, launchExtras(env)...)
	}
	return Staged{commit: func(ctx context.Context) error {
		out, stderr, err := mutatingAdb(ctx, "launch", args...)
		combined := string(stderr) + " " + string(out)
		if isAndroidDeviceNotConnected(combined) {
			return fmt.Errorf("device not connected: %s", id)
		}
		lower := strings.ToLower(combined)
		if strings.Contains(lower, "no activities found") ||
			strings.Contains(lower, "no packages found") ||
			strings.Contains(lower, "does not exist") ||
			strings.Contains(lower, "unable to resolve intent") {
			return fmt.Errorf("app not installed or has no launcher activity: %s", bundleID)
		}
		if err != nil {
			_, detail := launchDiagnostics(args, string(stderr))
			return fmt.Errorf("adb start: %w\n%s", scrubLaunchError(err, env[launchTokenName]), truncate(detail, 200))
		}
		return nil
	}}, nil
}

// LaunchIDExtra names the extra that stamps one launch. A development build
// serves an extra's launch once: Android relaunches a task whose process
// died with its original intent, and the same stamp coming back tells the
// app that run is over (its SPYDER_APP_CHANNEL points at a listener that is
// gone). Fresh for every `am start`.
const LaunchIDExtra = "SPYDER_LAUNCH_ID"

// launchExtras is the `am start` extras for env: each variable as a string
// extra, plus the launch's stamp. A caller's own LaunchIDExtra is dropped.
func launchExtras(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		if k != LaunchIDExtra {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var args []string
	for _, k := range keys {
		// The value is free text on the device's command line: one word.
		args = append(args, "--es", k, shellWord(env[k]))
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		// No stamp: the app cannot tell a relaunch from a launch, so a
		// restored task may redial a stale channel or re-apply a mute.
		slog.Warn("android launch: no launch id stamped; a relaunch of this launch cannot be recognised", "err", err)
	} else {
		args = append(args, "--es", LaunchIDExtra, hex.EncodeToString(id[:]))
	}
	return args
}

// androidLauncherComponent returns "package/activity" for the package's
// MAIN/LAUNCHER activity via `cmd package resolve-activity --brief`.
func androidLauncherComponent(ctx context.Context, id, bundleID string) (string, error) {
	if err := checkPackage(bundleID); err != nil {
		return "", err
	}
	out, stderr, err := adbProbe(ctx,
		"-s", id, "shell", "cmd", "package", "resolve-activity", "--brief",
		"-a", "android.intent.action.MAIN",
		"-c", "android.intent.category.LAUNCHER",
		bundleID,
	)
	combined := string(stderr) + " " + string(out)
	if isAndroidDeviceNotConnected(combined) {
		return "", fmt.Errorf("device not connected: %s", id)
	}
	if err != nil {
		return "", fmt.Errorf("resolve launcher for %s: %w\n%s", bundleID, err, truncate(combined, 200))
	}
	// Output is typically:
	//   priority=0 preferredOrder=0 match=… isDefault=false
	//   com.example.app/.MainActivity
	// Prefer the last non-empty line that looks like a component.
	var comp string
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, "=") {
			continue
		}
		if strings.Contains(line, "/") {
			comp = line
		}
	}
	if comp == "" {
		return "", fmt.Errorf("no MAIN/LAUNCHER activity for %s", bundleID)
	}
	// resolve-activity may return ".MainActivity" with a package prefix
	// already, or "pkg/.Act" — both work with am start -n.
	return comp, nil
}

// TerminateApp stops an app via `adb shell am force-stop <pkg>`.
func (a *AndroidAdapter) TerminateApp(id, bundleID string) error {
	return a.TerminateAppContext(manualRequest(), id, bundleID)
}

// runningProbeAnswer turns pidof's status into a word. A pidof that
// could not run is neither answer.
const runningProbeAnswer = `case $? in 0) echo RUNNING;; 1) echo NOT_RUNNING;; *) echo UNKNOWN;; esac`

// androidRunningProbe is the shell line that asks whether pkg, already
// checked to be a package name, has a process.
func androidRunningProbe(pkg string) string {
	return "pidof " + pkg + " >/dev/null; " + runningProbeAnswer
}

func (a *AndroidAdapter) TerminateAppContext(ctx context.Context, id, bundleID string) error {
	if id == "" || bundleID == "" {
		return errors.New("device id and bundle_id are required")
	}
	if err := checkPackage(bundleID); err != nil {
		return err
	}
	_, stderr, err := mutatingAdb(ctx, "force-stop", "-s", id, "shell", "am", "force-stop", bundleID)
	if isAndroidDeviceNotConnected(string(stderr)) {
		return fmt.Errorf("device not connected: %s", id)
	}
	if err != nil {
		return fmt.Errorf("adb force-stop: %w\n%s", err, truncate(string(stderr), 200))
	}
	// force-stop exits 0 whether or not the app went. pidof behind a
	// shell test tells "not running" apart from an adb that failed.
	gone, err := awaitExit(ctx, androidExitWait, func() (bool, error) {
		out, stderr, err := adbProbe(ctx, "-s", id, "shell", androidRunningProbe(bundleID))
		if err != nil {
			return false, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
		}
		switch strings.TrimSpace(string(out)) {
		case "NOT_RUNNING":
			return true, nil
		case "RUNNING":
			return false, nil
		}
		return false, fmt.Errorf("unexpected answer %q", truncate(string(out), 80))
	})
	switch {
	case err != nil:
		return fmt.Errorf("%w: force-stop of %s was sent, but its exit could not be confirmed: %w", ErrStillRunning, bundleID, err)
	case !gone:
		return fmt.Errorf("%w: %s survived force-stop", ErrStillRunning, bundleID)
	}
	return nil
}

// androidRotationValues maps canonical orientation names to the Android
// user_rotation setting value. Android's user_rotation is a clockwise
// rotation index: 0=portrait, 1=landscape-left (90° CW), 2=portrait-upside-down
// (180°), 3=landscape-right (270° CW / 90° CCW).
var androidRotationValues = map[string]int{
	"portrait":             0,
	"landscape-left":       1,
	"portrait-upside-down": 2,
	"landscape-right":      3,
}

// isEmulatorSerial returns true when serial matches the `emulator-*`
// pattern that `adb devices` uses for running Android emulators.
func isEmulatorSerial(serial string) bool {
	return strings.HasPrefix(serial, "emulator-")
}

// androidCurrentRotation reads the emulator's current user_rotation
// via `adb shell settings get system user_rotation`. Returns 0..3.
func androidCurrentRotation(serial string) (int, error) {
	out, stderr, err := androidAdbBG("-s", serial, "shell", "settings", "get", "system", "user_rotation")
	if err != nil {
		return 0, fmt.Errorf("adb settings get user_rotation: %w\n%s", err, truncate(string(stderr), 160))
	}
	val, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parse user_rotation %q: %w", strings.TrimSpace(string(out)), err)
	}
	return val, nil
}

// Rotate drives an Android emulator to the specified orientation by
// reading its current rotation and issuing the required number of
// `adb emu rotate` (90° CW) commands. Physical Android devices return
// an error — only emulator serials (matching "emulator-*") are supported.
func (a *AndroidAdapter) Rotate(id, orientation string) error {
	if id == "" {
		return errors.New("device identifier is empty")
	}
	if !isEmulatorSerial(id) {
		return errors.New("rotation on real Android devices is not supported; only Android emulators (serial prefix 'emulator-') support programmatic rotation")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return fmt.Errorf("adb not found in PATH: %w", err)
	}
	target, ok := androidRotationValues[orientation]
	if !ok {
		return fmt.Errorf("unsupported orientation %q; valid values: portrait, landscape-left, landscape-right, portrait-upside-down", orientation)
	}
	current, err := androidCurrentRotation(id)
	if err != nil {
		return fmt.Errorf("read current rotation: %w", err)
	}
	// adb emu rotate toggles 90° CW each call. Calculate how many rotations
	// are needed to reach the target orientation from the current one.
	steps := (target - current + 4) % 4
	for range steps {
		_, stderr, err := mutatingAdb(manualRequest(), "rotate", "-s", id, "emu", "rotate")
		if err != nil {
			return fmt.Errorf("adb emu rotate: %w\n%s", err, truncate(string(stderr), 160))
		}
	}
	return nil
}

// Crashes fetches crash reports from an Android device. It first attempts
// to pull tombstones from /data/tombstones/ via adb (root-capable devices
// only). When that fails or returns nothing, it falls back to parsing
// `adb logcat -b crash` output.
//
// The since filter is applied to tombstone mtimes (when available) and
// to the logcat timestamp. The process filter matches the process tag
// embedded in logcat lines. Reports are returned newest-first.
func (a *AndroidAdapter) Crashes(id string, since time.Time, process string) ([]CrashReport, error) {
	if id == "" {
		return nil, errors.New("device identifier is empty")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return nil, fmt.Errorf("adb not found in PATH: %w", err)
	}

	// Attempt tombstone pull first.
	reports, tombErr := androidTombstoneCrashes(id, since, process)
	if tombErr == nil && len(reports) > 0 {
		return reports, nil
	}

	// Fall back to logcat crash buffer.
	return androidLogcatCrashes(id, since, process)
}

// androidTombstoneCrashes tries to pull tombstone files from
// /data/tombstones/ via adb pull. Only works on rooted or
// adb-root-enabled devices.
func androidTombstoneCrashes(id string, since time.Time, process string) ([]CrashReport, error) {
	tmp, err := os.MkdirTemp("", "spyder-tombstones-*")
	if err != nil {
		return nil, fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)

	out, stderr, err := androidAdbBG("-s", id, "pull", "/data/tombstones/.", tmp)
	if err != nil {
		// Not root or directory doesn't exist — expected on non-rooted devices.
		return nil, fmt.Errorf("adb pull /data/tombstones: %v\n%s",
			err, truncate(string(stderr)+string(out), 200))
	}

	entries, err := os.ReadDir(tmp)
	if err != nil {
		return nil, fmt.Errorf("read pulled tombstones: %w", err)
	}

	var reports []CrashReport
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fpath := filepath.Join(tmp, e.Name())
		fi, err := e.Info()
		if err != nil {
			continue
		}
		mtime := fi.ModTime().UTC()
		if !since.IsZero() && mtime.Before(since) {
			continue
		}
		data, err := os.ReadFile(fpath)
		if err != nil {
			continue
		}
		cr := parseTombstone(data, mtime, process)
		if cr == nil {
			continue
		}
		reports = append(reports, *cr)
	}

	sort.Slice(reports, func(i, j int) bool {
		return reports[i].Timestamp.After(reports[j].Timestamp)
	})
	return reports, nil
}

// parseTombstone extracts a CrashReport from a tombstone file. Returns
// nil when the process filter is set and the tombstone doesn't match.
func parseTombstone(data []byte, mtime time.Time, processFilter string) *CrashReport {
	cr := CrashReport{Timestamp: mtime, Raw: string(data)}
	// Tombstone header lines look like:
	//   pid: 1234, tid: 1234, name: my_process  >>> com.example.app <<<
	// or just:
	//   Cmd line: com.example.app
	for _, line := range strings.SplitN(string(data), "\n", 30) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "pid:") {
			// Extract name: field.
			if i := strings.Index(line, "name: "); i >= 0 {
				rest := line[i+len("name: "):]
				if j := strings.Index(rest, " "); j > 0 {
					cr.Process = rest[:j]
				} else {
					cr.Process = strings.TrimSpace(rest)
				}
			}
		} else if strings.HasPrefix(line, "Cmd line:") {
			cr.Process = strings.TrimSpace(strings.TrimPrefix(line, "Cmd line:"))
		} else if strings.HasPrefix(line, "signal ") || strings.HasPrefix(line, "Abort message:") {
			if cr.Reason == "" {
				cr.Reason = line
			}
		}
		if cr.Process != "" && cr.Reason != "" {
			break
		}
	}

	if processFilter != "" && !strings.EqualFold(cr.Process, processFilter) {
		return nil
	}
	return &cr
}

// logcatCrashRE matches the start of an AndroidRuntime crash block:
//
//	MM-DD HH:MM:SS.mmm  PID  TID E AndroidRuntime: FATAL EXCEPTION: <thread>
var logcatCrashRE = regexp.MustCompile(`^(\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d+)\s+\d+\s+\d+\s+\w\s+(\S+)\s*:\s+(.*)`)

// androidLogcatCrashes reads the crash logcat buffer and parses crash
// blocks. When since is non-zero, it passes the timestamp to logcat via
// -T; otherwise it reads the full crash buffer.
func androidLogcatCrashes(id string, since time.Time, processFilter string) ([]CrashReport, error) {
	args := []string{"-s", id, "logcat", "-b", "crash", "-d", "-v", "threadtime"}
	if !since.IsZero() {
		// adb logcat -T accepts "MM-DD HH:MM:SS.mmm" or a Unix timestamp.
		args = append(args, "-T", since.Format("01-02 15:04:05.000"))
	}
	out, stderr, err := readAdb(manualRequest(), args...)
	combined := string(stderr) + " " + string(out)
	if isAndroidDeviceNotConnected(combined) {
		return nil, fmt.Errorf("device not connected: %s", id)
	}
	if err != nil {
		return nil, fmt.Errorf("adb logcat: %w\n%s", err, truncate(string(stderr), 200))
	}
	return parseLogcatCrashBuffer(string(out), since, processFilter), nil
}

// parseLogcatCrashBuffer splits logcat output into per-process crash
// blocks and returns one CrashReport per block.
func parseLogcatCrashBuffer(output string, since time.Time, processFilter string) []CrashReport {
	var reports []CrashReport
	var curProc, curReason string
	var curTS time.Time
	var curLines []string

	flush := func() {
		if curProc == "" {
			return
		}
		if processFilter != "" && !strings.EqualFold(curProc, processFilter) {
			curProc, curReason, curTS, curLines = "", "", time.Time{}, nil
			return
		}
		reports = append(reports, CrashReport{
			Process:   curProc,
			Reason:    curReason,
			Timestamp: curTS,
			Raw:       strings.Join(curLines, "\n"),
		})
		curProc, curReason, curTS, curLines = "", "", time.Time{}, nil
	}

	for _, line := range strings.Split(output, "\n") {
		m := logcatCrashRE.FindStringSubmatch(line)
		if m == nil {
			if curProc != "" {
				curLines = append(curLines, line)
			}
			continue
		}
		tsStr, tag, msg := m[1], m[2], m[3]
		// Logcat timestamp has no year; assume current year.
		ts, err := time.Parse("2006 01-02 15:04:05.000", fmt.Sprintf("%d %s", time.Now().Year(), tsStr))
		if err != nil {
			ts = time.Time{}
		} else {
			ts = ts.UTC()
		}
		if !since.IsZero() && !ts.IsZero() && ts.Before(since) {
			continue
		}
		if strings.Contains(msg, "FATAL EXCEPTION") {
			// A FATAL EXCEPTION line starts a new crash block.
			flush()
			curProc = tag
			curTS = ts
			curReason = msg
			curLines = []string{line}
		} else if curProc != "" {
			// Continuation line within an open crash block.
			curLines = append(curLines, line)
		}
	}
	flush()

	sort.Slice(reports, func(i, j int) bool {
		return reports[i].Timestamp.After(reports[j].Timestamp)
	})
	return reports
}

// androidDeviceRecordPath is where screenrecord writes on the device.
const androidDeviceRecordPath = "/sdcard/spyder-recording.mp4"

// StartRecording starts `adb shell screenrecord` on the device. The
// screenrecord binary writes to androidDeviceRecordPath on the device;
// dest is the local path the file will be pulled to by the stopFn.
//
// The command runs in the background; stopFn sends SIGINT so the mp4 is
// properly finalised before we pull it.
func (a *AndroidAdapter) StartRecording(id, dest string) (func() error, int, error) {
	if id == "" {
		return nil, 0, errors.New("adb: device identifier is empty")
	}
	if dest == "" {
		return nil, 0, errors.New("adb: dest path is required")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return nil, 0, fmt.Errorf("adb not found in PATH: %w", err)
	}

	// Remove stale recording from a previous interrupted session.
	_, _, _ = mutatingAdb(manualRequest(), "recording cleanup", "-s", id, "shell", "rm", "-f", androidDeviceRecordPath)

	cmd := exec.Command("adb", append(androidSelector(manualRequest(), id), "shell", "screenrecord",
		"--bit-rate", "4000000",
		androidDeviceRecordPath,
	)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := startRecordingCommand(id, cmd); err != nil {
		return nil, 0, fmt.Errorf("adb screenrecord: %w", err)
	}

	pid := cmd.Process.Pid
	stopFn := func() error {
		// SIGINT the local adb shell; it propagates to screenrecord on device.
		if sigErr := cmd.Process.Signal(syscall.SIGINT); sigErr != nil && !errors.Is(sigErr, os.ErrProcessDone) {
			// Fall back to killing screenrecord on device via adb killall.
			_, _, _ = mutatingAdb(manualRequest(), "stop recording", "-s", id, "shell", "killall", "-SIGINT", "screenrecord")
		}
		// Wait for the local adb shell to exit.
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		case <-done:
		}
		// Pull the recorded file to dest.
		if _, _, pullErr := androidAdbBG("-s", id, "pull", androidDeviceRecordPath, dest); pullErr != nil {
			return fmt.Errorf("adb pull %s → %s: %w", androidDeviceRecordPath, dest, pullErr)
		}
		// Clean up on device.
		_, _, _ = mutatingAdb(manualRequest(), "recording cleanup", "-s", id, "shell", "rm", "-f", androidDeviceRecordPath)
		return nil
	}

	return stopFn, pid, nil
}

// StopRecording signals the local adb shell (which propagates to screenrecord
// on device) via SIGINT. For full cleanup including the device-side pull,
// use the stopFn returned by StartRecording directly. This method exists to
// satisfy the Adapter interface.
func (a *AndroidAdapter) StopRecording(id string, pid int) error {
	if pid <= 0 {
		return fmt.Errorf("adb StopRecording: invalid pid %d", pid)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("adb StopRecording: find process %d: %w", pid, err)
	}
	if sigErr := proc.Signal(syscall.SIGINT); sigErr != nil && !errors.Is(sigErr, os.ErrProcessDone) {
		_, _, _ = mutatingAdb(manualRequest(), "stop recording", "-s", id, "shell", "killall", "-SIGINT", "screenrecord")
	}
	return nil
}

// InstallApp installs an APK via `adb -s <serial> install -r <path>`.
// The -r flag replaces an existing installation if present.
//
// Before install, best-effort settings suppress Google Play Protect
// prompts that otherwise fire on every sideload of an unsigned/debug
// APK ("Send app for a security check?"). Those dialogs block first
// launch and show up on every device when agents fan-out deploy.
func (a *AndroidAdapter) InstallApp(id, path string) error {
	return a.InstallAppContext(manualRequest(), id, path)
}

// InstallAppContext is InstallApp that ends with ctx: a cancelled ctx
// kills adb, which abandons the install session, so the app on the
// device is either the old one or the new one, never a mix.
func (a *AndroidAdapter) InstallAppContext(ctx context.Context, id, path string) error {
	return Mutate(ctx, id, "install", nil, func(ctx context.Context) (Staged, error) { return a.StageInstall(ctx, id, path) })
}

// StageInstall is an install's preparation, for Mutate: the settings
// that keep Play Protect from prompting, written under ctx, and the
// build's transfer to a staging file on the device; the commit is the
// install of that file (`pm install -r`, which removes the staging file
// as it ends) and the app's OBB files, nothing else.
//
// The transfer is in the preparation so that the last check before the
// app is replaced (the guard, asked before each command) comes after it:
// a transfer of a large build takes long enough for the owner to start
// dictating in the meantime (🎯T315).
func (a *AndroidAdapter) StageInstall(ctx context.Context, id, path string) (Staged, error) {
	if id == "" || path == "" {
		return Staged{}, errors.New("device id and path are required")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return Staged{}, fmt.Errorf("adb not found in PATH: %w", err)
	}
	if err := CheckStage(ctx, "install preparation"); err != nil {
		return Staged{}, err
	}
	// Unattended installs never change device-wide package verification;
	// they read it, and go ahead only when the device says no prompt can
	// appear.
	if Unattended(ctx) {
		if err := checkSilentADBInstall(ctx, id); err != nil {
			return Staged{}, err
		}
	} else {
		suppressPlayProtectPrompts(ctx, id)
	}
	if err := ctx.Err(); err != nil {
		return Staged{}, fmt.Errorf("install cancelled while the device was being prepared: %w", err)
	}
	staging, err := newStagingAPK()
	if err != nil {
		return Staged{}, err
	}
	// A partial transfer or refused install leaves the staged copy ours
	// to remove. Once submitted, the device-side script owns it.
	rollback := func() error { return removeStagingAPK(ctx, id, staging) }
	out, stderr, err := mutatingAdb(ctx, "APK staging", "-s", id, "push", path, staging)
	if refusedBeforeSending(ctx, err) {
		return Staged{}, err
	}
	if ctx.Err() != nil {
		return Staged{rollback: rollback}, fmt.Errorf("install cancelled while the build was being transferred: %w", ctx.Err())
	}
	if err != nil {
		combined := string(stderr) + " " + string(out)
		if isAndroidDeviceNotConnected(combined) {
			return Staged{rollback: rollback}, fmt.Errorf("device not connected: %s", id)
		}
		return Staged{rollback: rollback}, fmt.Errorf("adb push (staging the build): %w\n%s", err, truncate(combined, 300))
	}
	submitted := false
	return Staged{
		commit: func(ctx context.Context) error {
			err := a.submitInstall(ctx, id, staging)
			submitted = !refusedBeforeSending(ctx, err)
			return err
		},
		rollback: func() error {
			if submitted {
				return nil
			}
			return rollback()
		},
	}, nil
}

// stagingAPKRE is the only name a staged build may have on the device.
var stagingAPKRE = regexp.MustCompile(`^/data/local/tmp/spyder-[0-9a-f]{16}\.apk$`)

type apkDowngradeKey struct{}

// WithAPKDowngrade allows Android to accept a lower version if its
// package manager permits it. Unattended installs cannot use it.
func WithAPKDowngrade(ctx context.Context) context.Context {
	return context.WithValue(ctx, apkDowngradeKey{}, true)
}

func APKDowngradeAllowed(ctx context.Context) bool {
	return interactive(ctx) && ctx.Value(apkDowngradeKey{}) == true
}

func newStagingAPK() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("naming the staging file: %w", err)
	}
	return "/data/local/tmp/spyder-" + hex.EncodeToString(b[:]) + ".apk", nil
}

// ErrInstalledCleanup is a confirmed install whose temporary file
// could not be removed. Retrying the install would misreport its outcome.
var ErrInstalledCleanup = errors.New("installed, but staged APK cleanup failed")

const cleanupFailedMarker = "spyder-staging-cleanup-failed"

// pmInstallScript installs a staged build and removes it, keeping the
// install's exit status.
func pmInstallScript(staging string, allowDowngrade bool) string {
	flags := "-r"
	if allowDowngrade {
		flags += " -d"
	}
	return "pm install " + flags + " " + staging + "; s=$?; rm -f " + staging + " || echo " + cleanupFailedMarker + " >&2; exit $s"
}

func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// Retain routing permission but never the spent stage or its policy.
	base := manualRequest()
	if Unattended(ctx) {
		base = WithUnattended(context.Background())
		if WirelessAllowed(ctx) {
			base = AllowWireless(base)
		}
	}
	return context.WithTimeout(base, 15*time.Second)
}

// removeStagingAPK removes a staged build that was not installed (the
// install refused by its last check, or cancelled, or failed before it
// ran). Removing it disturbs nobody, so it is its own change with no
// owner check, under a context that the install's end does not cancel.
func removeStagingAPK(ctx context.Context, id, staging string) error {
	rctx, cancel := cleanupContext(ctx)
	defer cancel()
	return Mutate(rctx, id, "install", func(ctx context.Context) error {
		if Operation(ctx) != "staged APK removal" {
			return ErrOutsideStage
		}
		return ctx.Err()
	}, func(pctx context.Context) (Staged, error) {
		_, stderr, err := mutatingAdb(pctx, "staged APK removal", "-s", id, "shell", "rm", "-f", staging)
		if err != nil {
			return Staged{}, fmt.Errorf("cleanup of %s on %s failed: %w: %s", staging, id, err, truncate(string(stderr), 160))
		}
		return Staged{}, nil
	})
}

// submitInstall is the install and only the install: the staged build,
// installed by the package manager.
func (a *AndroidAdapter) submitInstall(ctx context.Context, id, staging string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errNotSubmitted, err)
	}
	script := pmInstallScript(staging, APKDowngradeAllowed(ctx))
	out, stderr, err := mutatingAdb(ctx, "install", "-s", id, "shell", script)
	if refusedBeforeSending(ctx, err) {
		return err
	}
	if ctx.Err() != nil && err != nil {
		return fmt.Errorf("install cancelled after submission, outcome unknown: %w", ctx.Err())
	}
	combined := string(stderr) + " " + string(out)
	if isAndroidDeviceNotConnected(combined) {
		return fmt.Errorf("device not connected: %s", id)
	}
	if err != nil {
		return fmt.Errorf("pm install: %w\n%s", err, truncate(combined, 300))
	}
	// pm install may exit 0 but include Failure in its output.
	if strings.Contains(strings.ToUpper(string(out)), "FAILURE") {
		return fmt.Errorf("pm install failed: %s", truncate(combined, 300))
	}
	if strings.Contains(string(stderr), cleanupFailedMarker) {
		if err := removeStagingAPK(ctx, id, staging); err != nil {
			return fmt.Errorf("%w: %w", ErrInstalledCleanup, err)
		}
	}
	return nil
}

var installSettings = [][2]string{
	{"verifier_verify_adb_installs", "0"},
	{"package_verifier_user_consent", "-1"},
	{"upload_apk_enable", "0"},
}

// adbVerifySetting is the global setting that decides whether the
// package verifier (Play Protect) sees installs that come through adb
// (Settings.Global.PACKAGE_VERIFIER_INCLUDE_ADB, "Verify apps over USB"
// in developer options). An install by `pm install` from the shell is
// such an install. At 0 the package manager skips verification for it,
// so the consent and upload settings never get a verification in which
// to prompt, unless the ensure_verify_apps user restriction (set by a
// device policy) forces verification anyway. Unset ("null") means the
// platform default, which is 1. OEM installers that add their own
// confirmation (some Samsung and Xiaomi modes) are outside this check.
const adbVerifySetting = "verifier_verify_adb_installs"

// ensureVerifyRestriction forces verification of adb installs even
// when adbVerifySetting is 0.
const ensureVerifyRestriction = "ensure_verify_apps"

// restrictionsInForce returns the restrictions `dumpsys user` lists as
// in force for the current user, the one `pm install` installs for: that
// user's "Effective restrictions:" and the device-level "Device policy
// global restrictions:". Other users' lists (a work profile, a guest)
// and the guest template do not count. "none" and "null" mean empty.
func restrictionsInForce(dump string) []string {
	current := "0"
	for _, line := range strings.Split(dump, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Current user:"); ok {
			current = strings.TrimSpace(v)
			break
		}
	}
	var found []string
	user, userIndent := "", -1 // the UserInfo block we are inside, if any
	headerIndent := -1         // the restriction list we are reading, if any
	for _, line := range strings.Split(dump, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if headerIndent >= 0 {
			if indent > headerIndent {
				if trimmed != "none" && trimmed != "null" {
					found = append(found, trimmed)
				}
				continue
			}
			headerIndent = -1
		}
		if userIndent >= 0 && indent <= userIndent {
			user, userIndent = "", -1
		}
		if rest, ok := strings.CutPrefix(trimmed, "UserInfo{"); ok {
			user, _, _ = strings.Cut(rest, ":")
			userIndent = indent
			continue
		}
		switch {
		case trimmed == "Effective restrictions:" && userIndent >= 0 && user == current:
			headerIndent = indent
		case trimmed == "Device policy global restrictions:" && userIndent < 0:
			headerIndent = indent
		}
	}
	return found
}

// checkSilentADBInstall reads the device's own verification state and
// returns nil only when an adb install cannot raise a Play Protect
// prompt. It never writes. The refusal names what the device reported,
// so the caller knows what to change rather than guessing.
//
// Before 🎯T333 this demanded that all three installSettings carry the
// values an interactive install writes, which refused the owner's Fold:
// ADB verification was off there (so installs were silent) but
// upload_apk_enable was 1, which only matters when verification runs.
func checkSilentADBInstall(ctx context.Context, id string) error {
	rctx, cancel := boundedProbe(ctx, installCheckTimeout)
	defer cancel()
	out, stderr, err := adbProbe(rctx, "-s", id, "shell", "settings", "get", "global", adbVerifySetting)
	if err != nil {
		return unreadableForInstall(id, adbVerifySetting, stderr, err)
	}
	v := strings.TrimSpace(string(out))
	if v == "0" {
		dctx, dcancel := boundedProbe(ctx, installCheckTimeout)
		defer dcancel()
		dump, stderr, err := adbProbe(dctx, "-s", id, "shell", "dumpsys", "user")
		if err != nil {
			return unreadableForInstall(id, "the user restrictions", stderr, err)
		}
		if slices.Contains(restrictionsInForce(string(dump)), ensureVerifyRestriction) {
			return fmt.Errorf("unattended install on %s refused: a device policy sets the %s restriction, which makes Play Protect verify adb installs (and possibly prompt) although %s=0", id, ensureVerifyRestriction, adbVerifySetting)
		}
		return nil
	}
	if v == "" {
		v = "null"
	}
	return fmt.Errorf("unattended install on %s refused: the device verifies adb installs (%s=%s), so Play Protect may prompt; one interactive install turns that off, or switch off \"Verify apps over USB\" in developer options", id, adbVerifySetting, v)
}

// ErrDeviceUnreadable is a read that the unattended install needs
// before it may begin, and that could not be made: the device did not
// answer, so nothing is known about it. It is not a refusal. The install
// does not go ahead (an unattended install never risks a prompt on a
// device it could not read), and the caller retries the read on the
// next attempt.
var ErrDeviceUnreadable = errors.New("the device could not be read")

// unreadableForInstall words a failed read, with what adb said. The
// reads are of a settled device (`settings get`, `dumpsys user`), so a
// failure is the link or the device's shell, never the build. Before
// 2026-12-23 the message was only "exit status 1": adb's own words
// ("device offline") were dropped, the failure looked like a permanent
// refusal, and the Fold's standing order waited a day instead of
// retrying when its Wi-Fi link came back.
func unreadableForInstall(id, what string, stderr []byte, err error) error {
	detail := strings.TrimSpace(string(stderr))
	if detail != "" {
		detail = ": " + truncate(detail, 160)
	}
	return fmt.Errorf("%w: cannot read %s on %s to tell whether an unattended install would prompt: %w%s", ErrDeviceUnreadable, what, id, err, detail)
}

// suppressPlayProtectPrompts writes the global settings that keep
// Play Protect from nagging on adb sideloads. Best-effort: failures
// are ignored so a read-only profile still gets a plain adb install.
//
//   - verifier_verify_adb_installs=0  — skip package verifier on adb installs
//   - package_verifier_user_consent=-1 — decline "send unknown apps" (Play Protect)
//   - upload_apk_enable=0             — don't offer to upload APKs for scanning
func suppressPlayProtectPrompts(ctx context.Context, id string) {
	for _, kv := range installSettings {
		if ctx.Err() != nil {
			return
		}
		_, _, _ = mutatingAdb(ctx, "Play Protect setting", "-s", id, "shell", "settings", "put", "global", kv[0], kv[1])
	}
}

// UninstallApp removes a package via `adb -s <serial> uninstall <package>`.
func (a *AndroidAdapter) UninstallApp(id, bundleID string) error {
	if id == "" || bundleID == "" {
		return errors.New("device id and bundle_id are required")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return fmt.Errorf("adb not found in PATH: %w", err)
	}
	if err := checkPackage(bundleID); err != nil {
		return err
	}
	out, stderr, err := mutatingAdb(manualRequest(), "uninstall", "-s", id, "uninstall", bundleID)
	combined := string(stderr) + " " + string(out)
	if isAndroidDeviceNotConnected(combined) {
		return fmt.Errorf("device not connected: %s", id)
	}
	if err != nil {
		return fmt.Errorf("adb uninstall: %w\n%s", err, truncate(combined, 300))
	}
	return nil
}

// AppPID returns the process id of a running app via `adb shell pidof <pkg>`.
// Returns an error if the app is not running or pidof output is empty.
func (a *AndroidAdapter) AppPID(id, bundleID string) (int, error) {
	return a.AppPIDContext(manualRequest(), id, bundleID)
}

func (a *AndroidAdapter) AppPIDContext(ctx context.Context, id, bundleID string) (int, error) {
	if id == "" || bundleID == "" {
		return 0, errors.New("device id and bundle_id are required")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return 0, fmt.Errorf("adb not found in PATH: %w", err)
	}
	if err := checkPackage(bundleID); err != nil {
		return 0, err
	}
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", "pidof", bundleID)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil && (errors.Is(err, adbserver.ErrIdentity) || errors.Is(err, errNotSubmitted) || errors.Is(err, ErrOutsideStage)) {
		return 0, err
	}
	if isAndroidDeviceNotConnected(string(stderr)) {
		return 0, fmt.Errorf("device not connected: %s", id)
	}
	// pidof answers "none" with exit 1 and no words. Anything else is an
	// adb that failed, which says nothing about the app.
	if err != nil {
		var exit *exec.ExitError
		if strings.TrimSpace(string(stderr)) != "" || errors.Is(err, context.DeadlineExceeded) ||
			(errors.As(err, &exit) && exit.ExitCode() != 1) {
			return 0, fmt.Errorf("%w: %s: %s", errPIDUnread, bundleID, truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
		}
		return 0, fmt.Errorf("app not running: %s", bundleID)
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return 0, fmt.Errorf("app not running: %s", bundleID)
	}
	// pidof may return multiple PIDs; we take the first.
	fields := strings.Fields(s)
	pid, perr := strconv.Atoi(fields[0])
	if perr != nil || pid <= 0 {
		return 0, fmt.Errorf("unexpected pidof output for %s: %q", bundleID, s)
	}
	return pid, nil
}

// ApplyNetwork shapes network conditions on an Android emulator via the
// adb telnet console "network speed" and "network delay" commands.
//
// This ONLY works on Android emulators (avd) — not on physical Android
// devices. adb console commands are tunnelled to the emulator's control
// socket; they are silently ignored or errored by real hardware because
// real hardware has no emulator control plane.
//
// Packet-loss profiles (lossy-<pct>) are not supported by the adb console
// protocol. The adb emu network commands control speed and delay only.
// If you need loss emulation on Android, use Android Studio's built-in
// network profiler, or apply it at the host OS/router level.
func (a *AndroidAdapter) ApplyNetwork(id string, p network.NetworkProfile) error {
	if id == "" {
		return errors.New("device identifier is empty")
	}

	// Validate emulator accessibility: adb forward --list produces
	// output only for emulators (emulator-XXXX serials). Physical
	// devices will still accept the emu commands at the transport level,
	// but they'll silently fail. We proceed regardless and let the
	// emulator console error surface naturally.

	if p.IsOffline {
		// Offline: set speed to 0 in both directions. The adb console
		// accepts "0" as a valid speed value meaning "no traffic".
		if err := adbEmu(id, "network", "speed", "0"); err != nil {
			return fmt.Errorf("apply offline (speed 0): %w", err)
		}
		return nil
	}

	// Apply speed limit.
	if kw, ok := network.ADBSpeedClass(p); ok {
		if err := adbEmu(id, "network", "speed", kw); err != nil {
			return fmt.Errorf("apply speed %s: %w", kw, err)
		}
	} else if p.UploadKbps > 0 || p.DownloadKbps > 0 {
		// Numeric: "adb emu network speed <up> <down>"
		upStr := strconv.Itoa(p.UploadKbps)
		downStr := strconv.Itoa(p.DownloadKbps)
		if err := adbEmu(id, "network", "speed", upStr, downStr); err != nil {
			return fmt.Errorf("apply speed %s/%s kbps: %w", upStr, downStr, err)
		}
	} else {
		// Full speed (wifi / no limit).
		if err := adbEmu(id, "network", "speed", "full"); err != nil {
			return fmt.Errorf("apply full speed: %w", err)
		}
	}

	// Apply delay.
	if kw, ok := network.ADBDelayClass(p); ok {
		if err := adbEmu(id, "network", "delay", kw); err != nil {
			return fmt.Errorf("apply delay %s: %w", kw, err)
		}
	} else if p.DelayMs > 0 {
		if err := adbEmu(id, "network", "delay", strconv.Itoa(p.DelayMs)); err != nil {
			return fmt.Errorf("apply delay %d ms: %w", p.DelayMs, err)
		}
	} else {
		if err := adbEmu(id, "network", "delay", "none"); err != nil {
			return fmt.Errorf("apply delay none: %w", err)
		}
	}

	if p.LossPct > 0 {
		// Document the gap rather than silently ignoring it.
		return fmt.Errorf(
			"profile %q applied (speed/delay), but packet-loss (%d%%) is not supported "+
				"by the adb emulator console — use Android Studio's network profiler or a "+
				"host-level traffic shaper (tc/dummynet) for loss emulation",
			p.Name, p.LossPct,
		)
	}

	return nil
}

// ClearNetwork restores full-speed / no-delay conditions on an Android
// emulator by setting speed=full and delay=none.
func (a *AndroidAdapter) ClearNetwork(id string) error {
	if id == "" {
		return errors.New("device identifier is empty")
	}
	if err := adbEmu(id, "network", "speed", "full"); err != nil {
		return fmt.Errorf("clear network speed: %w", err)
	}
	if err := adbEmu(id, "network", "delay", "none"); err != nil {
		return fmt.Errorf("clear network delay: %w", err)
	}
	return nil
}

// adbEmu sends a command to the emulator console via `adb -s <id> emu
// <args...>`. The emulator console commands are available only on
// Android Virtual Devices (avd) — physical devices do not expose a
// console and will return an error.
func adbEmu(id string, args ...string) error {
	cmdArgs := append([]string{"-s", id, "emu"}, args...)
	out, stderr, err := mutatingAdb(manualRequest(), "emulator console", cmdArgs...)
	if err != nil {
		combined := string(stderr) + " " + string(out)
		if isAndroidDeviceNotConnected(combined) {
			return fmt.Errorf("device not connected: %s", id)
		}
		return fmt.Errorf("%w: %s", err, truncate(string(stderr), 200))
	}
	// The emulator console echoes "OK" on success. Some versions echo
	// "KO: ..." on failure but still exit 0. Surface that as an error.
	outStr := strings.TrimSpace(string(out))
	if strings.HasPrefix(outStr, "KO:") {
		// Physical device or unsupported command.
		msg := strings.TrimPrefix(outStr, "KO:")
		msg = strings.TrimSpace(msg)
		if strings.Contains(strings.ToLower(msg), "not supported") ||
			strings.Contains(strings.ToLower(msg), "unknown command") {
			return fmt.Errorf(
				"adb emu network commands are only supported on Android emulators, "+
					"not physical devices (emulator replied: %s)", msg)
		}
		return fmt.Errorf("emulator console error: %s", msg)
	}
	return nil
}

// ParseAndroidLogcatLine parses one threadtime or epoch logcat line.
// Unparsed, partial, and multiline records return ok=false; use
// AndroidLogDecoder when those records must be retained.
func ParseAndroidLogcatLine(line string) (LogLine, bool) {
	ll := NewAndroidLogDecoder().Push(line, 0)
	if ll.Diagnostic == nil || ll.Diagnostic.Parse.Status != "ok" {
		return LogLine{}, false
	}
	switch ll.Diagnostic.Raw.Format {
	case "android_logcat_threadtime", "android_logcat_epoch":
		return ll, true
	default:
		return LogLine{}, false
	}
}

// parseAndroidLogcatTimestamp parses MM-DD HH:MM:SS.mmm (no year, no
// TZ). Android's logcat emits in the device's local timezone, which in
// practice matches the host's local timezone (developer phones are
// typically set to the same TZ as the dev machine, and `adb logcat`
// doesn't translate). Interpret the parsed value in time.Local and
// add the current year, since logcat doesn't include either. Without
// the Local interpretation, a Sydney device's "08:54 local" entry
// would parse as 08:54 UTC, which is hours ahead of "now Sydney" and
// would get incorrectly filtered out by an `until = now+3s` window.
func parseAndroidLogcatTimestamp(s string) time.Time {
	t, _ := parseAndroidLocalTimestamp(s)
	return t
}

// expandAndroidLevel converts a single-letter logcat priority to a word.
func expandAndroidLevel(l string) string {
	switch l {
	case "V":
		return "verbose"
	case "D":
		return "debug"
	case "I":
		return "info"
	case "W":
		return "warning"
	case "E":
		return "error"
	case "F":
		return "fatal"
	case "S":
		return "silent"
	default:
		return strings.ToLower(l)
	}
}

// LogRange returns log lines from `adb logcat` between since and until.
// Uses --format=threadtime for structured output. Tag filter is passed
// as a logcat argument; process/regex are applied client-side.
func (a *AndroidAdapter) LogRange(ctx context.Context, id string, filter LogFilter, since, until time.Time) ([]LogLine, error) {
	if id == "" {
		return nil, errors.New("device identifier is empty")
	}
	bin := a.logcatCommand()
	if _, err := exec.LookPath(bin); err != nil {
		return nil, fmt.Errorf("adb not found: %w", err)
	}

	args := append(androidSelector(WithInteractive(ctx), id), "logcat", "--format=threadtime", "-d")
	if !since.IsZero() {
		// -t accepts "MM-DD HH:MM:SS.mmm" format.
		args = append(args, "-t", since.Format("01-02 15:04:05.000"))
	}
	if filter.Tag != "" {
		args = append(args, filter.Tag+":V", "*:S")
	}

	var regexFilter *regexp.Regexp
	var err error
	if filter.Regex != "" {
		regexFilter, err = regexp.Compile(filter.Regex)
		if err != nil {
			return nil, fmt.Errorf("invalid regex: %w", err)
		}
	}

	// logcat -d dumps a buffer that can hold 16 MB: bounded as a bulk
	// read: ended at five minutes or its caller's deadline, whichever is first.
	rctx, cancel := boundedProbe(ctx, adbBulkTimeout)
	defer cancel()
	out, stderr, runErr := runCaptureCtx(rctx, bin, args...)
	if runErr != nil {
		if errors.Is(rctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("adb logcat timed out, the device or its link did not answer in time: %w (%v)", rctx.Err(), runErr)
		}
		return nil, fmt.Errorf("adb logcat: %v\n%s", runErr, truncate(string(stderr), 200))
	}

	readAt := time.Now()
	dec := NewAndroidLogDecoder()
	var lines []LogLine
	offset := int64(0)
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "" {
			offset++
			continue
		}
		ll, keep := acceptAndroidLine(dec, line, offset, filter, regexFilter, since, until)
		offset += int64(len(line)) + 1
		if !keep {
			continue
		}
		if ll.Diagnostic != nil && (ll.Diagnostic.HostReceipt.Source == "" || ll.Diagnostic.HostReceipt.Source == "unavailable") {
			ll.Diagnostic.HostReceipt = HostClock(readAt, "host_buffer_read")
		}
		lines = append(lines, ll)
	}
	return lines, nil
}

// LogStream pumps live logcat lines into out until ctx is cancelled.
func (a *AndroidAdapter) LogStream(ctx context.Context, id string, filter LogFilter, out chan<- LogLine) error {
	if id == "" {
		return errors.New("device identifier is empty")
	}
	bin := a.logcatCommand()
	if _, err := exec.LookPath(bin); err != nil {
		return fmt.Errorf("adb not found: %w", err)
	}

	args := append(androidSelector(ctx, id), "logcat", "--format=threadtime")
	if filter.Tag != "" {
		args = append(args, filter.Tag+":V", "*:S")
	}

	var regexFilter *regexp.Regexp
	if filter.Regex != "" {
		var err error
		regexFilter, err = regexp.Compile(filter.Regex)
		if err != nil {
			return fmt.Errorf("invalid regex: %w", err)
		}
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start adb logcat: %w", err)
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	dec := NewAndroidLogDecoder()
	offset := int64(0)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			offset++
			continue
		}
		ll, keep := acceptAndroidLine(dec, line, offset, filter, regexFilter, time.Time{}, time.Time{})
		offset += int64(len(line)) + 1
		if !keep {
			continue
		}
		if ll.Diagnostic != nil && (ll.Diagnostic.HostReceipt.Source == "" || ll.Diagnostic.HostReceipt.Source == "unavailable") {
			ll.Diagnostic.HostReceipt = HostClock(time.Now(), "host_receipt")
		}
		select {
		case out <- ll:
		case <-ctx.Done():
			reapLogcat(cmd)
			return nil
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		reapLogcat(cmd)
		return fmt.Errorf("adb logcat read: %w", err)
	}
	reapLogcat(cmd)
	if ctx.Err() != nil {
		return nil
	}
	return nil
}

// reapLogcat kills the logcat process group and waits so a cancelled
// capture cannot leave its adb client behind. Other devices have their
// own processes and are not signalled.
func reapLogcat(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	_ = cmd.Wait()
}

// Screenshot captures a PNG via `adb shell screencap -p`. The subcommand
// writes the PNG to stdout, which we return unchanged; on a device with
// several displays it captures the active display by id.
func (a *AndroidAdapter) Screenshot(id string) ([]byte, error) {
	return a.ScreenshotContext(manualRequest(), id)
}

func (a *AndroidAdapter) ScreenshotContext(ctx context.Context, id string) ([]byte, error) {
	if id == "" {
		return nil, errors.New("device identifier is empty")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return nil, fmt.Errorf("adb not found in PATH: %w", err)
	}
	// A device with several displays (a foldable) captures the active
	// one; see ScreenshotDisplay (🎯T296).
	res, err := a.ScreenshotDisplay(ctx, id, "")
	return res.PNG, err
}

// SubmitWiFiBounce sends the interactive reconnect tool's one write: the
// script of lanprobe.WiFiBounce, whole, in one submission. notSent says it
// never left the Mac. Otherwise the reply proves little, because the
// script cuts the link it was sent over: the caller reads stdout for the
// device's acknowledgement and then the device's journal.
func SubmitWiFiBounce(ctx context.Context, id, script string) (stdout []byte, notSent bool, err error) {
	stdout, stderr, err := mutatingAdb(ctx, "svc wifi bounce", "-s", id, "shell", script)
	if err != nil {
		notSent = errors.Is(err, errNotSubmitted) || errors.Is(err, ErrOutsideStage)
		if msg := strings.TrimSpace(string(stderr)); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return stdout, notSent, err
}
