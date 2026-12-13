// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/goios"
	"github.com/marcelocantos/spyder/internal/wedge"
)

// runDoctor implements `spyder doctor [--fix]`. It probes the iOS
// device stack for the known wedge: usbmuxd's third-party-visible
// device list desyncs from CoreDevice's view, blocking every go-ios
// RPC. Recovery is `killall usbmuxd` (launchd respawns it within
// ~1s) which requires root.
//
// Without --fix, doctor only diagnoses and prints any recommended
// action. With --fix, it shells out to spyder-killusbmuxd via sudo;
// the sudoers entry the user installs makes that auth-free.
//
// Exit codes:
//   - 0: healthy (or --fix succeeded and post-fix probe is healthy)
//   - 2: diagnosed unhealthy without --fix (or --fix didn't recover)
//   - 3: setup error (binary missing, command unavailable)
//
// (🎯T66.)
//
// 🎯T99.6: doctor writes findings into wedge.RecordDoctorFinding so the
// wedge monitor, doctor CLI, and health surfaces share one diagnosis
// (LastDoctorFinding) rather than parallel paths.
func runDoctor(args []string) {
	fix := false
	jsonOut := false
	for _, a := range args {
		switch a {
		case "--fix":
			fix = true
		case "--json":
			jsonOut = true
		case "--install-sudoers":
			installSudoers()
			return
		case "--help", "-h":
			fmt.Print(`Usage: spyder doctor [--fix] [--json] [--install-sudoers]

Probes the local iOS device stack and reports inconsistencies between
xcrun devicectl's view and go-ios's usbmux view.

  --fix              If wedged, run the bundled spyder-killusbmuxd
                     helper via sudo to restart usbmuxd.
  --json             Emit a machine-readable report.
  --install-sudoers  One-time setup: install a sudoers.d entry that
                     grants NOPASSWD sudo for the bundled
                     spyder-killusbmuxd helper, so --fix runs without
                     a password prompt. Requires one sudo invocation
                     to write to /etc/sudoers.d/.
`)
			return
		default:
			fmt.Fprintf(os.Stderr, "doctor: unknown flag %q\n", a)
			os.Exit(2)
		}
	}

	report := probeDevices()
	// Share diagnosis with wedge monitor / health surfaces (🎯T99.6).
	detail := "healthy"
	if report.UsbmuxWedge {
		detail = "usbmux_parity_wedge"
	}
	wedge.RecordDoctorFinding(report.UsbmuxWedge, detail)
	report.SharedFinding = wedge.LastDoctorFinding()

	if jsonOut {
		raw, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(raw))
	} else {
		printDoctorReport(report)
		fmt.Printf("shared_finding: wedged=%v detail=%q updated=%s\n",
			report.SharedFinding.Wedged, report.SharedFinding.Detail,
			report.SharedFinding.UpdatedAt.Format(time.RFC3339))
	}

	if !report.UsbmuxWedge {
		if report.unfixed() {
			os.Exit(2)
		}
		return
	}
	if !fix {
		fmt.Println()
		fmt.Println("Re-run with --fix to invoke the bundled spyder-killusbmuxd helper.")
		os.Exit(2)
	}

	helper, err := findKillHelper()
	if err != nil {
		fmt.Fprintf(os.Stderr, "doctor: %v\n", err)
		os.Exit(3)
	}
	fmt.Printf("\ndoctor: invoking `sudo %s` to restart usbmuxd…\n", helper)
	cmd := exec.Command("sudo", helper)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "doctor: helper failed: %v\n", err)
		os.Exit(2)
	}

	// Give launchd a moment to respawn usbmuxd and re-enumerate.
	time.Sleep(2 * time.Second)
	post := probeDevices()
	fmt.Println()
	fmt.Println("Post-fix:")
	printDoctorReport(post)
	if post.UsbmuxWedge {
		fmt.Fprintln(os.Stderr, "doctor: usbmux is still missing devices after fix — device-side state may also be stuck (try unplug+replug)")
		os.Exit(2)
	}
	// --fix cures only the usbmux wedge; anything else still fails.
	if post.unfixed() {
		os.Exit(2)
	}
}

// unfixed reports findings --fix does not cure: iOS setup pressure and a
// current adb Local Network fault (🎯T196.1).
func (r doctorReport) unfixed() bool {
	return len(r.IOSSetupPressure) > 0 || r.adbLocalNetDenied()
}

// doctorReport is the result of one device-stack probe.
type doctorReport struct {
	IOSSetupPressure []goios.SetupPressure `json:"ios_setup_pressure,omitempty"`
	DevicectlUDIDs   []string              `json:"devicectl_udids"`
	UsbmuxUDIDs      []string              `json:"usbmux_udids"`
	SharedFinding    wedge.DoctorFinding   `json:"shared_finding,omitempty"`
	IOUSBIOSCount    int                   `json:"iousb_ios_count"`
	MissingFromMux   []string              `json:"missing_from_usbmux,omitempty"`
	UsbmuxWedge      bool                  `json:"usbmux_wedge"`
	IosBinary        string                `json:"ios_binary"`
	IosBinaryError   string                `json:"ios_binary_error,omitempty"`
	DevicectlError   string                `json:"devicectl_error,omitempty"`
	IOUSBError       string                `json:"iousb_error,omitempty"`
	// 🎯T196.1: the adb server's Local Network access for Wi-Fi phones.
	ADBLocalNetwork *adbserver.LocalNetwork `json:"adb_local_network,omitempty"`
	ADBServerPID    int                     `json:"adb_server_pid,omitempty"`
	ADBChargedTo    string                  `json:"adb_charged_to,omitempty"`
	// ADBChargeUnknown: this macOS does not expose the responsibility
	// call, so Spyder cannot attribute or auto-recover the adb server.
	ADBChargeUnknown bool `json:"adb_charge_unknown,omitempty"`
}

// adbLocalNetStale bounds how old a recorded Local Network fault may be
// and still count: the daemon rewrites it at least once a minute while
// the fault lasts.
const adbLocalNetStale = 10 * time.Minute

// adbLocalNetDenied reports a confirmed or host-wide Local Network fault
// that is still current. A suspected one is shown but does not fail.
func (r doctorReport) adbLocalNetDenied() bool {
	ln := r.ADBLocalNetwork
	return ln != nil && (ln.State == adbserver.LocalNetServerDenied || ln.State == adbserver.LocalNetHostDenied) &&
		time.Since(ln.Checked) < adbLocalNetStale
}

// probeDevices runs both `xcrun devicectl list devices` and `bin/ios
// list`, classifies the result. UsbmuxWedge fires when devicectl
// sees N>0 connected iOS devices and usbmux sees fewer.
func probeDevices() doctorReport {
	r := doctorReport{IOSSetupPressure: daemonSetupPressure()}
	if ln, err := adbserver.LoadLocalNetwork(); err == nil {
		r.ADBLocalNetwork = &ln
	}
	var known bool
	r.ADBServerPID, r.ADBChargedTo, known = adbserver.ServerCharge()
	r.ADBChargeUnknown = !known
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r.IosBinary = resolveBundledIOSBinary()
	if r.IosBinary == "" {
		r.IosBinaryError = "bundled `ios` binary not found (expected next to spyder under bin/ or libexec/spyder/)"
	} else {
		out, err := exec.CommandContext(ctx, r.IosBinary, "list").Output()
		if err != nil {
			r.IosBinaryError = fmt.Sprintf("ios list failed: %v", err)
		} else {
			var resp struct {
				DeviceList []string `json:"deviceList"`
			}
			if jerr := json.Unmarshal(out, &resp); jerr != nil {
				r.IosBinaryError = fmt.Sprintf("ios list output unparseable: %v", jerr)
			} else {
				r.UsbmuxUDIDs = resp.DeviceList
			}
		}
	}

	tmp, terr := os.MkdirTemp("", "spyder-doctor-*")
	if terr == nil {
		defer os.RemoveAll(tmp)
		path := filepath.Join(tmp, "devices.json")
		_ = exec.CommandContext(ctx, "xcrun", "devicectl", "list", "devices", "--quiet", "--json-output", path).Run()
		if data, err := os.ReadFile(path); err == nil {
			var parsed struct {
				Result struct {
					Devices []struct {
						ConnectionProperties struct {
							TunnelState   string `json:"tunnelState"`
							TransportType string `json:"transportType"`
						} `json:"connectionProperties"`
						HardwareProperties struct {
							UDID     string `json:"udid"`
							Platform string `json:"platform"`
						} `json:"hardwareProperties"`
					} `json:"devices"`
				} `json:"result"`
			}
			if jerr := json.Unmarshal(data, &parsed); jerr == nil {
				for _, d := range parsed.Result.Devices {
					if d.ConnectionProperties.TunnelState == "connected" && d.HardwareProperties.UDID != "" {
						r.DevicectlUDIDs = append(r.DevicectlUDIDs, d.HardwareProperties.UDID)
					}
				}
			} else {
				r.DevicectlError = fmt.Sprintf("devicectl output unparseable: %v", jerr)
			}
		} else {
			r.DevicectlError = fmt.Sprintf("devicectl read failed: %v", err)
		}
	} else {
		r.DevicectlError = fmt.Sprintf("tempdir for devicectl: %v", terr)
	}

	// IOUSB ground truth — the kernel's view of attached iOS devices.
	// Catches the idle-wedge case where devicectl reports no connected
	// tunnels (so the devicectl-vs-usbmux check above sees nothing to
	// flag) but the device is physically attached and just missing
	// from usbmux's third-party table.
	if count, err := wedge.USBAttachedIOSCount(); err != nil {
		r.IOUSBError = fmt.Sprintf("ioreg: %v", err)
	} else {
		r.IOUSBIOSCount = count
	}

	muxSet := map[string]bool{}
	for _, u := range r.UsbmuxUDIDs {
		muxSet[u] = true
	}
	for _, u := range r.DevicectlUDIDs {
		if !muxSet[u] {
			r.MissingFromMux = append(r.MissingFromMux, u)
		}
	}
	// Wedge fires if EITHER signal disagrees with usbmux:
	//   - devicectl says a device is connected that usbmux can't see, or
	//   - IOUSB sees more iOS devices than usbmux does.
	// The IOUSB check catches the idle case the devicectl filter misses.
	if (len(r.DevicectlUDIDs) > 0 && len(r.MissingFromMux) > 0) ||
		(r.IOUSBError == "" && r.IOUSBIOSCount > len(r.UsbmuxUDIDs)) {
		r.UsbmuxWedge = true
	}
	return r
}

func daemonSetupPressure() []goios.SetupPressure {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := getHealth(ctx)
	if err != nil {
		return nil
	}
	var report doctorReport
	if json.Unmarshal(raw, &report) != nil {
		return nil
	}
	return report.IOSSetupPressure
}

func printDoctorReport(r doctorReport) {
	if r.ADBServerPID != 0 {
		fmt.Printf("adb server:              pid %d, Local Network charged to %s\n", r.ADBServerPID, orNone(r.ADBChargedTo))
	}
	if r.ADBChargeUnknown {
		fmt.Println("⚠ adb Wi-Fi: this macOS does not say which process the adb server is charged to; Spyder will not restart it to regain Local Network access")
	}
	if ln := r.ADBLocalNetwork; ln != nil && time.Since(ln.Checked) < adbLocalNetStale {
		switch {
		case r.adbLocalNetDenied():
			fmt.Printf("⚠ adb Wi-Fi: %s\n", ln.Detail)
			if ln.WaitingFor != "" {
				fmt.Printf("   → restart waiting for: %s\n", ln.WaitingFor)
			}
		case ln.State == adbserver.LocalNetSuspected:
			fmt.Printf("• adb Wi-Fi: %s\n", ln.Detail)
		case ln.State == adbserver.LocalNetOK && ln.ReachedBy != 0:
			fmt.Printf("✓ adb Wi-Fi: adb server pid %d attached a phone over Wi-Fi\n", ln.ReachedBy)
		}
	}
	for _, p := range r.IOSSetupPressure {
		fmt.Printf("⚠ iOS %s setup slots exhausted on %s (%d/%d occupied, %d refused). Check this device's connection.\n", p.Stage, p.Device, p.Active, p.Limit, p.Refusals)
	}
	fmt.Printf("ios binary:              %s\n", r.IosBinary)
	if r.IosBinaryError != "" {
		fmt.Printf("  (error: %s)\n", r.IosBinaryError)
	}
	fmt.Printf("devicectl iOS UDIDs:     %s\n", joinOrNone(r.DevicectlUDIDs))
	if r.DevicectlError != "" {
		fmt.Printf("  (error: %s)\n", r.DevicectlError)
	}
	fmt.Printf("usbmux iOS UDIDs:        %s\n", joinOrNone(r.UsbmuxUDIDs))
	if r.IOUSBError != "" {
		fmt.Printf("IOUSB iOS-device count:  (error: %s)\n", r.IOUSBError)
	} else {
		fmt.Printf("IOUSB iOS-device count:  %d\n", r.IOUSBIOSCount)
	}
	if r.UsbmuxWedge {
		if len(r.MissingFromMux) > 0 {
			fmt.Printf("⚠ usbmux is missing: %s\n", joinOrNone(r.MissingFromMux))
		}
		if r.IOUSBError == "" && r.IOUSBIOSCount > len(r.UsbmuxUDIDs) {
			fmt.Printf("⚠ IOUSB sees %d iOS device(s) but usbmux only sees %d — kernel attached, usbmux lost track.\n",
				r.IOUSBIOSCount, len(r.UsbmuxUDIDs))
		}
		fmt.Println("   → usbmuxd's third-party visibility table has desynced.")
		fmt.Println("   → recovery: restart usbmuxd (`sudo killall usbmuxd`; launchd respawns it).")
	} else if len(r.UsbmuxUDIDs) > 0 {
		fmt.Println("✓ usbmux, devicectl, and IOUSB agree on attached iOS devices.")
	} else {
		fmt.Println("(no iOS devices currently attached)")
	}
}

func joinOrNone(s []string) string {
	if len(s) == 0 {
		return "(none)"
	}
	return strings.Join(s, ", ")
}

// findKillHelper resolves the spyder-killusbmuxd binary path.
// Order: alongside the spyder binary (typical Homebrew layout) →
// $PATH lookup → return error.
func findKillHelper() (string, error) {
	const name = "spyder-killusbmuxd"
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("%s not found alongside spyder or in $PATH; install the spyder package or build bin/%s in the source tree", name, name)
}

// installSudoers writes a sudoers.d entry granting the current user
// NOPASSWD sudo for the bundled spyder-killusbmuxd helper. One sudo
// prompt at install time, none thereafter. Uses `visudo -c -f` to
// validate before installing (per sudoers best practice) and
// `install -m 0440 -o root -g wheel` for the atomic privileged copy.
func installSudoers() {
	helper, err := findKillHelper()
	if err != nil {
		fmt.Fprintf(os.Stderr, "doctor: %v\n", err)
		os.Exit(3)
	}
	// Resolve symlinks so the sudoers entry refers to the real path —
	// sudoers matches on the literal path, and a symlinked location
	// (e.g. /opt/homebrew/bin/spyder-killusbmuxd → ../Cellar/...) might
	// not match unless we name what the user actually invokes.
	// Pick whichever resolves first.
	resolved := helper
	if abs, err := filepath.Abs(helper); err == nil {
		resolved = abs
	}

	user := os.Getenv("USER")
	if user == "" {
		fmt.Fprintln(os.Stderr, "doctor: $USER is empty; can't compose the sudoers entry")
		os.Exit(3)
	}

	content := sudoersContent(user, resolved)

	tmp, err := os.CreateTemp("", "spyder-sudoers.*.tmp")
	if err != nil {
		fmt.Fprintf(os.Stderr, "doctor: tempfile: %v\n", err)
		os.Exit(3)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		fmt.Fprintf(os.Stderr, "doctor: write tempfile: %v\n", err)
		os.Exit(3)
	}
	if err := tmp.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "doctor: close tempfile: %v\n", err)
		os.Exit(3)
	}

	// Validate the sudoers syntax before asking sudo to install it.
	if vErr := exec.Command("visudo", "-c", "-f", tmpPath).Run(); vErr != nil {
		fmt.Fprintf(os.Stderr, "doctor: visudo rejected the generated sudoers content (%v)\n", vErr)
		fmt.Fprintf(os.Stderr, "  content was:\n%s\n", content)
		os.Exit(3)
	}

	const dest = "/etc/sudoers.d/spyder-killusbmuxd"
	fmt.Printf("doctor: installing sudoers entry at %s (one sudo prompt incoming)…\n", dest)
	fmt.Printf("        entry: %s ALL=(root) NOPASSWD: %s\n", user, resolved)
	cmd := exec.Command("sudo", "install", "-m", "0440", "-o", "root", "-g", "wheel", tmpPath, dest)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "doctor: sudo install failed: %v\n", err)
		os.Exit(2)
	}
	fmt.Println()
	fmt.Println("doctor: installed. From now on, `spyder doctor --fix` runs without a password prompt.")
}

// sudoersContent builds the body of /etc/sudoers.d/spyder-killusbmuxd
// for the given user and absolute helper path. Two directives:
//
//  1. `Defaults!<path> !authenticate` — bypass PAM auth (incl. TouchID)
//     for invocations of this specific command. Without this, sudo's
//     `-n` flag fails in non-tty contexts (e.g. the spyder daemon
//     under launchd) because pam_tid.so wants user interaction even
//     when NOPASSWD is set. With it, sudo skips PAM entirely for
//     this command and NOPASSWD does the rest.
//  2. `<user> ALL=(root) NOPASSWD: <path>` — the actual permission
//     grant. The path must match the daemon's literal invocation.
//
// Pure function — separated from installSudoers so the format is
// testable without touching /etc/.
func sudoersContent(user, resolved string) string {
	return fmt.Sprintf(`# Generated by `+"`"+`spyder doctor --install-sudoers`+"`"+` (🎯T66).
# Grants %s NOPASSWD sudo for the spyder usbmuxd-restart helper.
# The Defaults!…!authenticate line bypasses PAM (incl. TouchID) so the
# spyder daemon's `+"`"+`sudo -n`+"`"+` from a non-tty context succeeds — the
# auto-recovery path in `+"`"+`wedge.RunMonitor`+"`"+` depends on this.
Defaults!%s !authenticate
%s ALL=(root) NOPASSWD: %s
`, user, resolved, user, resolved)
}

// resolveBundledIOSBinary mirrors daemon.resolveIOSTunnelBinary's
// search order (SPYDER_IOS_TUNNEL_BINARY → libexec/spyder/ios →
// alongside the spyder binary → ios on $PATH). Kept local so doctor
// doesn't depend on internal/daemon.
//
// Symlinks on the spyder binary are resolved before computing the
// sibling layout — Homebrew flat-links bin/spyder into the Cellar's
// versioned bin/, and libexec/ is NOT flat-linked, so `..` from the
// flat bin/ misses the real libexec/spyder/ios.
func resolveBundledIOSBinary() string {
	if env := os.Getenv("SPYDER_IOS_TUNNEL_BINARY"); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env
		}
	}
	if exe, err := os.Executable(); err == nil {
		if candidate := iosBinaryAlongside(exe); candidate != "" {
			return candidate
		}
	}
	if p, err := exec.LookPath("ios"); err == nil {
		return p
	}
	return ""
}

// iosBinaryAlongside resolves any symlinks on exe and checks the two
// candidate sibling layouts (Homebrew + dev tree). Returns the first
// candidate that exists, or "" if neither does. Exported via the
// package boundary purely as test surface — production callers go
// through resolveBundledIOSBinary.
func iosBinaryAlongside(exe string) string {
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		resolved = exe
	}
	dir := filepath.Dir(resolved)
	for _, rel := range []string{
		filepath.Join("..", "libexec", "spyder", "ios"),
		"ios",
	} {
		candidate := filepath.Clean(filepath.Join(dir, rel))
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "(unknown)"
	}
	return s
}
