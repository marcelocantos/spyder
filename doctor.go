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
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/goios"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/wedge"
)

// runDoctor implements `spyder doctor [--fix]`. It probes the iOS
// device stack for the known wedge: usbmuxd's third-party-visible
// device list desyncs from CoreDevice's view, blocking every go-ios
// RPC. Recovery is `killall usbmuxd` (launchd respawns it within
// ~1s) which requires root.
//
// Without --fix, doctor only diagnoses and prints any recommended
// action. With --fix, it runs `sudo /usr/bin/killall usbmuxd`; the
// sudoers entry the user installs makes that auth-free.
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

  --fix              If wedged, restart usbmuxd with
                     sudo /usr/bin/killall usbmuxd.
  --json             Emit a machine-readable report.
  --install-sudoers  One-time setup: install a sudoers.d entry that
                     grants NOPASSWD sudo for exactly
                     /usr/bin/killall usbmuxd, so --fix and the
                     daemon's own recovery run without a password
                     prompt. Requires one sudo invocation to write to
                     /etc/sudoers.d/. Run it again after upgrading from
                     a spyder that granted the spyder-killusbmuxd
                     helper: that grant let any process running as you
                     become root. Doctor and the daemon's start report
                     such a grant, and a missing current one.
`)
			return
		default:
			fmt.Fprintf(os.Stderr, "doctor: unknown flag %q\n", a)
			os.Exit(2)
		}
	}

	report := probeDevices()
	report.ListenIssues = daemonListenIssues()
	g := sudoGrantProbe()
	report.SudoGrants = &g
	report.OwnerGateOff = report.OwnerGateOff || spydermcp.OwnerGateOff()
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
		fmt.Println("Re-run with --fix to restart usbmuxd (sudo killall usbmuxd).")
		os.Exit(2)
	}

	fmt.Printf("\ndoctor: invoking `sudo %s` to restart usbmuxd…\n", strings.Join(usbmuxdKill, " "))
	cmd := exec.Command("sudo", usbmuxdKill...)
	cmd.Stdin = os.Stdin
	out, err := cmd.CombinedOutput()
	os.Stdout.Write(out)
	// killall exits 1 when usbmuxd is not running; launchd starts it on
	// the next access, which is the outcome wanted.
	if err != nil && !wedge.NothingToKill(out) {
		fmt.Fprintf(os.Stderr, "doctor: restarting usbmuxd failed: %v\n", err)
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
	return len(r.IOSSetupPressure) > 0 || r.adbLocalNetDenied() || r.OwnerGateOff || len(r.ListenIssues) > 0 ||
		(r.SudoGrants != nil && r.SudoGrants.LegacyHelper == wedge.GrantPresent)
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
	// ADBKeepalive: why the adb server keeps wireless phones awake (🎯T357).
	ADBKeepalive string `json:"adb_keepalive,omitempty"`
	// SudoGrants: whether a grant from an older spyder (for the
	// user-replaceable spyder-killusbmuxd helper) is still live, and
	// whether the current grant is in place.
	SudoGrants *wedge.SudoGrants `json:"sudo_grants,omitempty"`
	// OwnerGateOff: the running daemon (or this shell, for a `spyder
	// serve` started from it) has SPYDER_OWNER_GATE=off.
	OwnerGateOff bool `json:"owner_gate_off,omitempty"`
	// ListenIssues: faults the running daemon reports in how it holds its
	// listening addresses (a failed [::1] bind).
	ListenIssues []string `json:"listen_issues,omitempty"`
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
	pressure, gateOff := daemonHealthFindings()
	r := doctorReport{IOSSetupPressure: pressure, OwnerGateOff: gateOff}
	if ln, err := adbserver.LoadLocalNetwork(); err == nil {
		r.ADBLocalNetwork = &ln
	}
	var known bool
	r.ADBServerPID, r.ADBChargedTo, known = adbserver.ServerCharge()
	r.ADBChargeUnknown = !known
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r.ADBKeepalive = adbserver.KeepaliveFault(ctx, r.ADBServerPID)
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

// daemonHealthFindings reads the running daemon's iOS setup pressure and
// whether its owner gate is off. Both are empty when no daemon answers.
func daemonHealthFindings() ([]goios.SetupPressure, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := getHealth(ctx)
	if err != nil {
		return nil, false
	}
	var report struct {
		IOSSetupPressure []goios.SetupPressure `json:"ios_setup_pressure"`
		OwnerGate        string                `json:"owner_gate"`
	}
	if json.Unmarshal(raw, &report) != nil {
		return nil, false
	}
	return report.IOSSetupPressure, report.OwnerGate == "off"
}

// daemonListenIssues reads the running daemon's listen faults, such as a
// failed [::1] bind. Empty when no daemon answers.
func daemonListenIssues() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := getHealth(ctx)
	if err != nil {
		return nil
	}
	var report struct {
		ListenIssues []string `json:"listen_issues"`
	}
	if json.Unmarshal(raw, &report) != nil {
		return nil
	}
	return report.ListenIssues
}

// sudoGrantProbe asks which passwordless sudo grants are in place. It
// reads the sudoers file or lists with `sudo -n -l`, and runs nothing.
var sudoGrantProbe = func() wedge.SudoGrants {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return wedge.ProbeSudoGrants(ctx, wedge.RealSudoProbe())
}

func printDoctorReport(r doctorReport) {
	for _, issue := range r.ListenIssues {
		fmt.Println("⚠ listen: " + issue)
	}
	if r.OwnerGateOff {
		fmt.Println("⚠ owner gate: OFF (" + spydermcp.OwnerGateEnv + "=off). Any process, emulator guest or app that reaches the daemon's port can act as this Mac's owner. Unset it and restart the daemon.")
	}
	if g := r.SudoGrants; g != nil {
		for _, p := range g.Problems() {
			fmt.Printf("⚠ sudo: %s.\n", p)
		}
		if len(g.Problems()) == 0 {
			fmt.Printf("✓ sudo: the grant for `%s` is in place and no grant from an older spyder is (%s)\n", strings.Join(usbmuxdKill, " "), g.Source)
		}
	}
	if r.ADBServerPID != 0 {
		fmt.Printf("adb server:              pid %d, Local Network charged to %s\n", r.ADBServerPID, orNone(r.ADBChargedTo))
	}
	if r.ADBKeepalive != "" {
		fmt.Printf("⚠ adb server: %s.\n   → when nothing is using a device, run `adb kill-server`; Spyder starts the replacement\n", r.ADBKeepalive)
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

// usbmuxdKill is the one command spyder runs as root: restart usbmuxd by
// killing it (launchd respawns it). It is a system program in a
// root-owned directory, named in full with its argument, so the sudoers
// grant covers exactly this and nothing an unprivileged process can
// replace. An older spyder's grant named the bundled spyder-killusbmuxd
// helper, which lives in Homebrew's tree and is writable by the user:
// any process running as the user could overwrite it and run as root.
var usbmuxdKill = wedge.RecoveryCommand

// rootOnly checks that path, followed through every symlink, is a file
// only root can replace: it and every directory above it are owned by
// root and not writable by group or others. A passwordless sudo grant
// for anything else is a grant of root to whoever can write it.
func rootOnly(path string) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if real, err = filepath.Abs(real); err != nil {
		return err
	}
	for p := real; ; p = filepath.Dir(p) {
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s: cannot read its owner", p)
		}
		if st.Uid != 0 {
			return fmt.Errorf("%s (from %s) is owned by uid %d, not root", p, path, st.Uid)
		}
		// The sticky bit keeps others from replacing entries they do not
		// own (/private/tmp); without it, group or other write is a way in.
		if fi.Mode().Perm()&0o022 != 0 && fi.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("%s (from %s) is writable by group or others (%v)", p, path, fi.Mode().Perm())
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

// sudoersUser is a login name that is safe to write into a sudoers file.
var sudoersUser = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// installSudoers writes a sudoers.d entry granting the current user
// NOPASSWD sudo for usbmuxdKill. One sudo prompt at install time, none
// thereafter. The content is validated with `visudo -c -f` before and
// after it is copied, and moved into place in one step, so a rejected
// file never becomes live.
func installSudoers() {
	if err := rootOnly(usbmuxdKill[0]); err != nil {
		fmt.Fprintf(os.Stderr, "doctor: refusing to grant passwordless sudo: %v\n", err)
		os.Exit(3)
	}
	user := os.Getenv("USER")
	if !sudoersUser.MatchString(user) {
		fmt.Fprintf(os.Stderr, "doctor: $USER is %q; can't compose the sudoers entry\n", user)
		os.Exit(3)
	}

	content := sudoersContent(user)

	// Check the syntax before asking for a password; visudo reads stdin.
	check := exec.Command("visudo", "-c", "-f", "-")
	check.Stdin = strings.NewReader(content)
	if out, vErr := check.CombinedOutput(); vErr != nil {
		fmt.Fprintf(os.Stderr, "doctor: visudo rejected the generated sudoers content (%v): %s\n", vErr, strings.TrimSpace(string(out)))
		fmt.Fprintf(os.Stderr, "  content was:\n%s\n", content)
		os.Exit(3)
	}

	const dest = "/etc/sudoers.d/spyder-killusbmuxd"
	// sudo ignores sudoers.d files with a dot in the name, so the staged
	// copy is inert until the rename. The content goes to root on stdin
	// and is written straight into the root-owned directory: no copy in a
	// directory this account can write, which another process could swap
	// between the check and the install. visudo checks the staged file
	// before it goes live, and a rejected one is removed.
	const staged = dest + ".new"
	fmt.Printf("doctor: installing sudoers entry at %s (one sudo prompt incoming)…\n", dest)
	fmt.Printf("        entry: %s ALL=(root) NOPASSWD: %s\n", user, strings.Join(usbmuxdKill, " "))
	cmd := exec.Command("sudo", "/bin/sh", "-c", installSudoersScript(staged, dest))
	cmd.Stdin = strings.NewReader(content)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "doctor: sudo install failed: %v\n", err)
		fmt.Fprintf(os.Stderr, "  content was:\n%s\n", content)
		os.Exit(2)
	}
	fmt.Println()
	fmt.Println("doctor: installed. From now on, `spyder doctor --fix` runs without a password prompt.")
	fmt.Println("        An entry from an older spyder (for the spyder-killusbmuxd helper) was replaced by this one.")
}

// installSudoersScript is the root shell script that writes stdin to
// staged with mode 0440, checks it with visudo and moves it to dest,
// removing it if anything fails. sudo reads the password from the
// terminal, not stdin, so stdin carries the content.
func installSudoersScript(staged, dest string) string {
	return fmt.Sprintf("set -e; umask 0337; rm -f %[1]q; trap 'rm -f %[1]q' EXIT; "+
		"cat > %[1]q; chown root:wheel %[1]q; chmod 0440 %[1]q; "+
		"visudo -c -f %[1]q >/dev/null; mv -f %[1]q %[2]q; trap - EXIT",
		staged, dest)
}

// sudoersContent builds the body of /etc/sudoers.d/spyder-killusbmuxd
// for the given user. Three lines:
//
//  1. `Cmnd_Alias` — the exact command with its argument. Everything
//     below refers to the alias, so neither line can widen to another
//     killall.
//  2. `Defaults!<alias> !authenticate` — bypass PAM auth (incl. TouchID)
//     for this command. Without this, sudo's `-n` flag fails in non-tty
//     contexts (e.g. the spyder daemon under launchd) because pam_tid.so
//     wants user interaction even when NOPASSWD is set.
//  3. `<user> ALL=(root) NOPASSWD: <alias>` — the permission grant.
//
// Pure function — separated from installSudoers so the format is
// testable without touching /etc/.
func sudoersContent(user string) string {
	return fmt.Sprintf(`# Generated by `+"`"+`spyder doctor --install-sudoers`+"`"+` (🎯T66).
# Grants %s passwordless sudo for exactly one command: restarting usbmuxd.
# The command is a system program only root can replace. Do not name a
# program under a directory your account can write to here: whoever can
# replace it becomes root.
# The Defaults line bypasses PAM (incl. TouchID) so the spyder daemon's
# `+"`"+`sudo -n`+"`"+` from a non-tty context succeeds — the auto-recovery path in
# `+"`"+`wedge.RunMonitor`+"`"+` depends on this.
Cmnd_Alias SPYDER_KILLUSBMUXD = %s
Defaults!SPYDER_KILLUSBMUXD !authenticate
%s ALL=(root) NOPASSWD: SPYDER_KILLUSBMUXD
`, user, strings.Join(usbmuxdKill, " "), user)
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
