// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/network"
)

// SimulatorAdapter talks to iOS simulators through `xcrun simctl`
// (🎯T188). Simulators are not USB devices, so go-ios cannot reach
// them; the handler routes a simulator UDID here instead of to the
// IOSAdapter.
type SimulatorAdapter struct{}

// NewSimulatorAdapter returns a new iOS simulator adapter.
func NewSimulatorAdapter() *SimulatorAdapter { return &SimulatorAdapter{} }

// simctlTimeout bounds one simctl call that is not an install.
const simctlTimeout = 60 * time.Second

func runSimctl(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) < 2 {
		return nil, errors.New("missing simctl target")
	}
	switch args[0] {
	case "list", "listapps":
	case "get_app_container":
		if len(args) != 4 || args[1] == "" || args[2] == "" || args[3] != "data" {
			return nil, ErrOutsideStage
		}
	case "spawn":
		if len(args) != 4 || args[2] != "launchctl" || args[3] != "list" {
			return nil, ErrOutsideStage
		}
	case "io":
		if len(args) < 3 || args[2] != "screenshot" {
			return nil, ErrOutsideStage
		}
	default:
		return nil, ErrOutsideStage
	}
	cmd := exec.CommandContext(ctx, "xcrun", append([]string{"simctl"}, args...)...)
	return cmd.Output()
}

// No external package can supply a free-form simctl command.
func simChange(ctx context.Context, env map[string]string, op, id string, args ...string) ([]byte, error) {
	limit := simctlTimeout
	if op == "install" || op == "bootstatus" {
		limit = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "xcrun", append([]string{"simctl", op, id}, args...)...)
	if len(env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range env {
			cmd.Env = append(cmd.Env, "SIMCTL_CHILD_"+k+"="+v)
		}
	}
	c := command{ctx, id, op, op}
	p, err := c.authorize()
	if err != nil {
		return nil, err
	}
	return c.simctl(p, cmd)
}
func (c *command) simctl(p *permit, cmd *exec.Cmd) ([]byte, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := c.consume(p); err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	if err != nil {
		_, detail := launchDiagnostics(cmd.Env, stderr.String())
		return out, fmt.Errorf("simctl %s: %w: %s", c.operation, err, truncate(detail, 240))
	}
	return out, nil
}

func ChangeSimulatorCallServices(ctx context.Context, id, verb string) error {
	if verb != "disable" && verb != "bootout" {
		return ErrOutsideStage
	}
	_, err := simChange(ctx, nil, "spawn", id, "launchctl", verb, "system/com.apple.telephonyutilities.callservicesd")
	return err
}
func DeleteSimulatorRuntime(ctx context.Context, id string) error {
	cmd := exec.CommandContext(ctx, "xcrun", "simctl", "runtime", "delete", id)
	c := command{ctx, id, "delete runtime", "delete runtime"}
	p, err := c.authorize()
	if err != nil {
		return err
	}
	_, err = c.simctl(p, cmd)
	return err
}
func CreateSimulator(ctx context.Context, name, kind, runtime string) ([]byte, error) {
	return simChange(ctx, nil, "create", name, kind, runtime)
}
func BootSimulator(ctx context.Context, id string, wait bool) error {
	if wait {
		_, err := simChange(ctx, nil, "bootstatus", id, "-b")
		return err
	}
	_, err := simChange(ctx, nil, "boot", id)
	return err
}
func DeleteSimulator(ctx context.Context, id string) error {
	_, err := simChange(ctx, nil, "delete", id)
	return err
}
func ShutdownSimulator(ctx context.Context, id string) error {
	_, err := simChange(ctx, nil, "shutdown", id)
	return err
}

// emulatorGone is how long ShutdownEmulator waits for the emulator to leave
// adb's list, and how often it looks.
var emulatorGone, emulatorGoneEvery = 10 * time.Second, 250 * time.Millisecond

// ShutdownEmulator asks the emulator to stop (`adb emu kill`) and then
// looks for it. The command goes over the connection it ends, so its reply
// does not say what happened: an emulator that stops can answer with an
// error, and one that answers OK can stay up. What counts is whether adb
// still lists it.
func ShutdownEmulator(ctx context.Context, id string) error {
	if !strings.HasPrefix(id, "emulator-") {
		return fmt.Errorf("not an emulator: %s", id)
	}
	_, stderr, err := mutatingAdb(ctx, "emulator shutdown", "-s", id, "emu", "kill")
	if errors.Is(err, errNotSubmitted) || errors.Is(err, ErrOutsideStage) {
		return fmt.Errorf("adb emu kill %s: %w: %s", id, err, stderr)
	}
	reply := "adb accepted it"
	if err != nil {
		reply = fmt.Sprintf("adb answered %v: %s", err, strings.TrimSpace(string(stderr)))
	}
	for deadline := time.Now().Add(emulatorGone); ; {
		raw, _, lerr := adbProbe(ctx, "devices", "-l")
		if lerr == nil && !adbLists(string(raw), id) {
			return nil
		}
		if !time.Now().Before(deadline) {
			if lerr != nil {
				return fmt.Errorf("adb emu kill %s: %s, and adb could not be asked whether the emulator stopped: %w", id, reply, lerr)
			}
			return fmt.Errorf("adb emu kill %s: %s, and the emulator was still listed by adb %s later", id, reply, emulatorGone)
		}
		select {
		case <-time.After(emulatorGoneEvery):
		case <-ctx.Done():
			return fmt.Errorf("adb emu kill %s: %s, and whether the emulator stopped was not seen: %w", id, reply, ctx.Err())
		}
	}
}

// adbLists reports whether `adb devices -l` output has a line for id.
func adbLists(devices, id string) bool {
	for line := range strings.SplitSeq(devices, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == id {
			return true
		}
	}
	return false
}

func simctlQuick(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), simctlTimeout)
	defer cancel()
	return runSimctl(ctx, args...)
}

// BootedSimulators lists booted simulators as device Info rows.
func BootedSimulators(ctx context.Context) ([]Info, error) {
	out, err := runSimctl(ctx, "list", "devices", "booted", "--json")
	if err != nil {
		return nil, err
	}
	var raw struct {
		Devices map[string][]struct {
			UDID       string `json:"udid"`
			Name       string `json:"name"`
			State      string `json:"state"`
			DeviceType string `json:"deviceTypeIdentifier"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("parse simctl devices: %w", err)
	}
	var infos []Info
	for runtime, devs := range raw.Devices {
		for _, d := range devs {
			if d.State != "Booted" {
				continue
			}
			infos = append(infos, Info{
				UUID:     d.UDID,
				Name:     d.Name,
				Platform: "ios",
				Model:    strings.TrimPrefix(d.DeviceType, "com.apple.CoreSimulator.SimDeviceType."),
				OS:       simRuntimeLabel(runtime) + " (simulator)",
			})
		}
	}
	return infos, nil
}

// simRuntimeLabel turns "com.apple.CoreSimulator.SimRuntime.iOS-18-6"
// into "iOS 18.6".
func simRuntimeLabel(id string) string {
	s := strings.TrimPrefix(id, "com.apple.CoreSimulator.SimRuntime.")
	platform, version, ok := strings.Cut(s, "-")
	if !ok {
		return s
	}
	return platform + " " + strings.ReplaceAll(version, "-", ".")
}

func (a *SimulatorAdapter) List() ([]Info, error) {
	ctx, cancel := context.WithTimeout(context.Background(), simctlTimeout)
	defer cancel()
	return BootedSimulators(ctx)
}

func (a *SimulatorAdapter) State(id string) (State, error) {
	return State{Notes: []string{"simulator: battery, thermal and storage are not applicable"}}, nil
}

func (a *SimulatorAdapter) Screenshot(id string) ([]byte, error) {
	res, err := a.ScreenshotDisplay(context.Background(), id, "")
	return res.PNG, err
}

// simApp is one entry of `simctl listapps`, converted to JSON.
type simApp struct {
	BundleID   string `json:"CFBundleIdentifier"`
	Display    string `json:"CFBundleDisplayName"`
	Name       string `json:"CFBundleName"`
	Executable string `json:"CFBundleExecutable"`
	Version    string `json:"CFBundleShortVersionString"`
	Type       string `json:"ApplicationType"` // "User" or "System"
}

func (a *SimulatorAdapter) apps(ctx context.Context, id string) (map[string]simApp, error) {
	out, err := runSimctl(ctx, "listapps", id)
	if err != nil {
		return nil, err
	}
	// listapps prints an old-style plist; plutil converts it to JSON.
	conv := exec.CommandContext(ctx, "plutil", "-convert", "json", "-o", "-", "-")
	conv.Stdin = bytes.NewReader(out)
	js, err := conv.Output()
	if err != nil {
		return nil, fmt.Errorf("simctl listapps: convert plist: %w", err)
	}
	return parseSimApps(js)
}

func parseSimApps(js []byte) (map[string]simApp, error) {
	var apps map[string]simApp
	if err := json.Unmarshal(js, &apps); err != nil {
		return nil, fmt.Errorf("simctl listapps: parse: %w", err)
	}
	return apps, nil
}

// ListApps lists user-installed apps, matching what IOSAdapter lists
// on a physical device.
func (a *SimulatorAdapter) ListApps(id string) ([]AppInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), simctlTimeout)
	defer cancel()
	return a.ListAppsContext(ctx, id)
}

func (a *SimulatorAdapter) ListAppsContext(ctx context.Context, id string) ([]AppInfo, error) {
	apps, err := a.apps(ctx, id)
	if err != nil {
		return nil, err
	}
	out := []AppInfo{}
	for bundle, app := range apps {
		if app.Type != "User" {
			continue
		}
		name := app.Display
		if name == "" {
			name = app.Name
		}
		out = append(out, AppInfo{BundleID: bundle, Name: name, Executable: app.Executable, Version: app.Version})
	}
	return out, nil
}

func (a *SimulatorAdapter) ResolveExecutable(id, bundleID string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), simctlTimeout)
	defer cancel()
	apps, err := a.apps(ctx, id)
	if err != nil {
		return "", false, err
	}
	app, ok := apps[bundleID]
	if !ok {
		return "", false, nil
	}
	return app.Executable, true, nil
}

func (a *SimulatorAdapter) LaunchApp(id, bundleID string, env map[string]string) error {
	_, err := simChange(manualRequest(), env, "launch", id, bundleID)
	return err
}
func (a *SimulatorAdapter) StageLaunch(ctx context.Context, id, bundle string, env map[string]string) (Staged, error) {
	return Staged{commit: func(ctx context.Context) error {
		out, err := simChange(ctx, env, "launch", id, bundle)
		if err == nil {
			ReportLaunchedPID(ctx, parseSimLaunchPID(string(out)))
		}
		return err
	}}, CheckStage(ctx, "simulator launch")
}

func (a *SimulatorAdapter) TerminateApp(id, bundleID string) error {
	return a.TerminateAppContext(manualRequest(), id, bundleID)
}
func (a *SimulatorAdapter) TerminateAppContext(ctx context.Context, id, bundleID string) error {
	if _, err := simChange(ctx, nil, "terminate", id, bundleID); err != nil {
		if strings.Contains(err.Error(), "found nothing to terminate") {
			return fmt.Errorf("%s is not running", bundleID)
		}
		return err
	}
	// simctl exits 0 once it has asked, whether or not the app went.
	gone, err := awaitExit(ctx, simExitWait, func() (bool, error) {
		probe, cancel := context.WithTimeout(ctx, simExitWait)
		defer cancel()
		out, err := runSimctl(probe, "spawn", id, "launchctl", "list")
		if err != nil {
			return false, fmt.Errorf("simctl launchctl list: %w", err)
		}
		if !strings.HasPrefix(string(out), "PID") {
			return false, fmt.Errorf("simctl launchctl list: unexpected answer %q", truncate(string(out), 80))
		}
		_, running := parseSimLaunchctlPID(string(out), bundleID)
		return !running, nil
	})
	switch {
	case err != nil:
		return fmt.Errorf("%w: terminate of %s was sent, but its exit could not be confirmed: %w", ErrStillRunning, bundleID, err)
	case !gone:
		return fmt.Errorf("%w: %s survived terminate", ErrStillRunning, bundleID)
	}
	return nil
}

// AppPID reads the app's pid from the simulator's launchd, where a
// running app is labelled UIKitApplication:<bundle-id>[...].
func (a *SimulatorAdapter) AppPID(id, bundleID string) (int, error) {
	out, err := simctlQuick("spawn", id, "launchctl", "list")
	if err != nil {
		return 0, err
	}
	if pid, ok := parseSimLaunchctlPID(string(out), bundleID); ok {
		return pid, nil
	}
	return 0, fmt.Errorf("%s is not running", bundleID)
}

func parseSimLaunchctlPID(list, bundleID string) (int, bool) {
	prefix := "UIKitApplication:" + bundleID + "["
	for _, line := range strings.Split(list, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.HasPrefix(fields[2], prefix) {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			return 0, false // "-": loaded but not running
		}
		return pid, true
	}
	return 0, false
}

func (a *SimulatorAdapter) InstallApp(id, path string) error {
	return InstallAppContext(manualRequest(), a, id, path)
}
func (a *SimulatorAdapter) StageInstall(ctx context.Context, id, path string) (Staged, error) {
	if id == "" || path == "" {
		return Staged{}, errors.New("device id and path are required")
	}
	if strings.HasSuffix(strings.ToLower(path), ".ipa") {
		return Staged{}, errors.New("simulators install .app bundles built for the simulator, not .ipa archives")
	}
	return Staged{commit: func(ctx context.Context) error {
		_, err := simChange(ctx, nil, "install", id, path)
		return err
	}}, CheckStage(ctx, "simulator install")
}

func (a *SimulatorAdapter) UninstallApp(id, bundleID string) error {
	if err := CheckStage(manualRequest(), "uninstall"); err != nil {
		return err
	}
	_, err := simChange(manualRequest(), nil, "uninstall", id, bundleID)
	return err
}

func (a *SimulatorAdapter) Rotate(id, orientation string) error {
	arg, ok := iosSimOrientations[orientation]
	if !ok {
		return fmt.Errorf("unknown orientation %q", orientation)
	}
	_, err := simChange(manualRequest(), nil, "io", id, "rotate", arg)
	return err
}

func (a *SimulatorAdapter) Crashes(id string, since time.Time, process string) ([]CrashReport, error) {
	return nil, errors.New("crash reports are not collected from simulators; see ~/Library/Logs/DiagnosticReports on the host")
}

func (a *SimulatorAdapter) ApplyNetwork(string, network.NetworkProfile) error {
	return errors.New("network shaping is not supported on simulators")
}

func (a *SimulatorAdapter) ClearNetwork(string) error {
	return errors.New("network shaping is not supported on simulators")
}

func (a *SimulatorAdapter) LogRange(ctx context.Context, id string, filter LogFilter, since, until time.Time) ([]LogLine, error) {
	return nil, errors.New("log range is not supported on simulators; use `xcrun simctl spawn <udid> log show`")
}

func (a *SimulatorAdapter) LogStream(ctx context.Context, id string, filter LogFilter, out chan<- LogLine) error {
	return errors.New("log stream is not supported on simulators; use `xcrun simctl spawn <udid> log stream`")
}

// StartRecording starts `xcrun simctl io <id> recordVideo <dest>` in the
// background. The process runs until StopRecording sends it SIGINT.
func (a *SimulatorAdapter) StartRecording(id, dest string) (func() error, int, error) {
	if id == "" {
		return nil, 0, errors.New("simctl: device identifier is empty")
	}
	if dest == "" {
		return nil, 0, errors.New("simctl: dest path is required")
	}

	// Remove the file if it already exists so simctl doesn't complain.
	_ = os.Remove(dest)

	cmd := exec.Command("xcrun", "simctl", "io", id, "recordVideo", dest)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := startRecordingCommand(id, cmd); err != nil {
		return nil, 0, fmt.Errorf("simctl recordVideo: %w", err)
	}

	pid := cmd.Process.Pid
	stopFn := func() error {
		// SIGINT causes simctl to flush and close the mp4 cleanly.
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		// Wait up to 10 s for clean shutdown so the caller can rely on the file.
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		case <-done:
		}
		return nil
	}

	return stopFn, pid, nil
}

// StopRecording sends SIGINT to the simctl process and waits for it
// to flush and exit. pid is the value returned by StartRecording.
func (a *SimulatorAdapter) StopRecording(id string, pid int) error {
	if pid <= 0 {
		return fmt.Errorf("simctl StopRecording: invalid pid %d", pid)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("simctl StopRecording: find process %d: %w", pid, err)
	}
	if err := proc.Signal(syscall.SIGINT); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("simctl StopRecording: signal %d: %w", pid, err)
	}
	return nil
}

var _ Adapter = (*SimulatorAdapter)(nil)

func StopEmulatorProcess(ctx context.Context, id string, pid int) error {
	if pid <= 1 || !Unattended(ctx) {
		return ErrOutsideStage
	}
	c := command{ctx, id, "shutdown", "emulator SIGTERM"}
	p, err := c.authorize()
	if err != nil {
		return err
	}
	if err := c.consume(p); err != nil {
		return err
	}
	return syscall.Kill(pid, syscall.SIGTERM)
}
