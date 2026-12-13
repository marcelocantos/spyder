// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/inventory"
)

// wirelessLab is a stub adb that runs each device's shell commands for
// real, in a directory standing for that phone's /data/local/tmp, so the
// on-device identity guard is executed rather than pattern-matched. The
// file "t7" names the phone transport 7 reaches; rewriting it is an adb
// server restart that hands the number to another phone.
type wirelessLab struct {
	t   *testing.T
	dir string
}

func newWirelessLab(t *testing.T) *wirelessLab {
	dir := t.TempDir()
	t.Setenv("SPYDER_DATA_DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	l := &wirelessLab{t: t, dir: dir}
	l.write("inventory.json", `[{"alias":"Fold","platform":"android","android_serial":"PHONE"},{"alias":"Other","platform":"android","android_serial":"OTHER"}]`, 0o600)
	for _, d := range []string{"PHONE", "OTHER"} {
		if err := os.MkdirAll(filepath.Join(dir, "dev", d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The phone's own commands. DEV names the phone running them.
	l.write("sha256sum", "#!/bin/sh\nshasum -a 256 \"$@\"\n", 0o700)
	l.write("getprop", "#!/bin/sh\ncase \"$1\" in ro.serialno) echo \"$DEV\";; sys.boot_completed) echo 1;; esac\n", 0o700)
	l.write("settings", "#!/bin/sh\ncase \"$3\" in verifier_verify_adb_installs) echo 0;; package_verifier_user_consent) echo -1;; upload_apk_enable) echo 0;; esac\n", 0o700)
	l.write("pm", "#!/bin/sh\necho \"pm $*\" >> \"$LAB/dev/$DEV/pm.log\"\necho Success\n", 0o700)
	l.write("am", "#!/bin/sh\necho \"am $*\" >> \"$LAB/dev/$DEV/am.log\"\n", 0o700)
	l.write("adb", `#!/bin/sh
LAB="$SPYDER_DATA_DIR"; export LAB
echo "$*" >> "$LAB/adb.log"
dev=""
case "$1" in
  -s) grep -q "^$2 device" "$LAB/devices" && dev="$2"; shift 2;;
  -t) [ "$2" = 7 ] && dev="$(cat "$LAB/t7")"; shift 2;;
  devices) cat "$LAB/devices"; exit 0;;
esac
[ -n "$dev" ] || { echo "error: device not found" >&2; exit 1; }
case "$1" in
  shell)
    shift
    script="$(printf '%s' "$*" | sed "s#/data/local/tmp/#$LAB/dev/$dev/#g")"
    DEV="$dev" PATH="$LAB:$PATH" exec sh -c "$script";;
  reverse) echo "reverse $dev $*" >> "$LAB/reverse.log";;
  push) cp "$2" "$(printf '%s' "$3" | sed "s#/data/local/tmp/#$LAB/dev/$dev/#")";;
  *) exit 1;;
esac
`, 0o700)
	return l
}

func (l *wirelessLab) write(name, body string, mode os.FileMode) {
	l.t.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, name), []byte(body), mode); err != nil {
		l.t.Fatal(err)
	}
}

func (l *wirelessLab) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(l.dir, name))
	return string(b)
}

// enroll plants both phones' secrets over USB, then leaves them on Wi-Fi
// only, with PHONE on transport 7.
func (l *wirelessLab) enroll() {
	l.t.Helper()
	for _, d := range []string{"PHONE", "OTHER"} {
		l.write("devices", d+" device usb:1 transport_id:1\n", 0o600)
		if _, err := adbserver.EnrollUSB(l.t.Context(), "adb", inventory.New(), adbserver.ParseTransports(d + " device usb:1 transport_id:1\n")[0]); err != nil {
			l.t.Fatal(err)
		}
	}
	l.write("devices", "192.168.1.2:3333 device transport_id:7\n", 0o600)
	l.write("t7", "PHONE", 0o600)
}

func wirelessCtx(t *testing.T) context.Context {
	return AllowWireless(WithUnattended(t.Context()))
}

func TestWirelessInstallReachesEnrolledPhone(t *testing.T) {
	l := newWirelessLab(t)
	l.enroll()
	apk := filepath.Join(l.dir, "app.apk")
	l.write("app.apk", "APK-BYTES", 0o600)
	if err := InstallGuarded(wirelessCtx(t), t.Context(), NewAndroidAdapter(), "PHONE", apk, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("install over verified Wi-Fi: %v\nadb log:\n%s", err, l.read("adb.log"))
	}
	if got := l.read("dev/PHONE/pm.log"); !strings.Contains(got, "pm install -r ") {
		t.Fatalf("PHONE pm log %q", got)
	}
	if got := l.read("dev/OTHER/pm.log"); got != "" {
		t.Fatalf("OTHER received %q", got)
	}
	// Every device command went over transport 7 behind the guard; no
	// unguarded -t command and no push.
	for line := range strings.SplitSeq(strings.TrimSpace(l.read("adb.log")), "\n") {
		if strings.HasPrefix(line, "-t 7 ") && !strings.Contains(line, adbserver.IdentityMismatch) &&
			!strings.HasPrefix(line, "-t 7 shell getprop ro.serialno") && !strings.HasPrefix(line, "-t 7 shell { printf") {
			t.Fatalf("unguarded command over Wi-Fi: %q", line)
		}
		if strings.Contains(line, " push ") {
			t.Fatalf("push over Wi-Fi: %q", line)
		}
	}
	// The staged copy carried the build and was removed by the install.
	matches, _ := filepath.Glob(filepath.Join(l.dir, "dev/PHONE/spyder-*.apk"))
	if len(matches) != 0 {
		t.Fatalf("staging file left: %v", matches)
	}
}

// The adb server restarts between Spyder's identity check and a command,
// and transport 7 now reaches another enrolled phone. The command must
// not run there, and the install must stop with the identity error.
func TestWirelessInstallAbortsWhenTransportRecycled(t *testing.T) {
	for _, at := range []string{"APK staging", "install"} {
		t.Run(at, func(t *testing.T) {
			l := newWirelessLab(t)
			l.enroll()
			apk := filepath.Join(l.dir, "app.apk")
			l.write("app.apk", "APK-BYTES", 0o600)
			// The guard is asked after the route was chosen and proven
			// and before the command is sent: the exact window.
			guard := func(ctx context.Context) error {
				if Operation(ctx) == at {
					l.write("t7", "OTHER", 0o600)
				}
				return nil
			}
			err := InstallGuarded(wirelessCtx(t), t.Context(), NewAndroidAdapter(), "PHONE", apk, guard)
			if !errors.Is(err, adbserver.ErrIdentity) {
				t.Fatalf("install after recycle: %v\nadb log:\n%s", err, l.read("adb.log"))
			}
			for _, d := range []string{"PHONE", "OTHER"} {
				if got := l.read("dev/" + d + "/pm.log"); got != "" {
					t.Fatalf("%s pm log %q", d, got)
				}
			}
			if matches, _ := filepath.Glob(filepath.Join(l.dir, "dev/OTHER/spyder-*.apk")); len(matches) != 0 {
				t.Fatalf("build written to the wrong phone: %v", matches)
			}
		})
	}
}

// A launch's commands (force-stop, start) abort the same way.
func TestWirelessLaunchAbortsWhenTransportRecycled(t *testing.T) {
	l := newWirelessLab(t)
	l.enroll()
	ctx := wirelessCtx(t)
	err := Mutate(ctx, "PHONE", "terminate", func(context.Context) error {
		l.write("t7", "OTHER", 0o600)
		return nil
	}, func(ctx context.Context) (Staged, error) {
		_, _, err := mutatingAdb(ctx, "force-stop", "-s", "PHONE", "shell", "am", "force-stop", "com.example.app")
		return Staged{}, err
	})
	if !errors.Is(err, adbserver.ErrIdentity) {
		t.Fatalf("force-stop after recycle: %v\n%s", err, l.read("adb.log"))
	}
	if got := l.read("dev/OTHER/am.log"); got != "" {
		t.Fatalf("OTHER received %q", got)
	}
}

// adb reverse cannot carry a guard: it is proven before and after, and a
// recycle in between is refused and the mapping removed.
func TestWirelessReverseProvenAround(t *testing.T) {
	l := newWirelessLab(t)
	l.enroll()
	ctx := wirelessCtx(t)
	reverse := func(guard func(context.Context) error) error {
		return Mutate(ctx, "PHONE", "launch", guard, func(ctx context.Context) (Staged, error) {
			return Staged{}, NewAndroidAdapter().ReverseTCPContext(ctx, "PHONE", 4567)
		})
	}
	if err := reverse(func(context.Context) error { return nil }); err != nil {
		t.Fatalf("reverse over verified Wi-Fi: %v\n%s", err, l.read("adb.log"))
	}
	if got := l.read("reverse.log"); got != "reverse PHONE reverse --no-rebind tcp:4567 tcp:4567\n" {
		t.Fatalf("reverse log %q", got)
	}
	l.write("reverse.log", "", 0o600)
	err := reverse(func(context.Context) error { l.write("t7", "OTHER", 0o600); return nil })
	if !errors.Is(err, adbserver.ErrIdentity) {
		t.Fatalf("reverse after recycle: %v", err)
	}
	if got := l.read("reverse.log"); strings.Contains(got, "--no-rebind") {
		t.Fatalf("reverse sent to an unproven transport: %q", got)
	}
}

// Without AllowWireless (the power policy, idle halt) unattended work
// stays on USB, and USB wins whenever it is present.
func TestWirelessOnlyWhenAllowedAndUSBAbsent(t *testing.T) {
	l := newWirelessLab(t)
	l.enroll()
	if _, _, err := adbProbe(WithUnattended(t.Context()), "-s", "PHONE", "shell", "getprop", "ro.build.id"); err == nil {
		t.Fatal("unattended probe without AllowWireless reached Wi-Fi")
	}
	l.write("devices", "192.168.1.2:3333 device transport_id:7\nPHONE device usb:1 transport_id:2\n", 0o600)
	l.write("adb.log", "", 0o600)
	if _, _, err := adbProbe(wirelessCtx(t), "-s", "PHONE", "shell", "getprop", "ro.build.id"); err != nil {
		t.Fatal(err)
	}
	if got := l.read("adb.log"); !strings.Contains(got, "-s PHONE shell getprop ro.build.id") || strings.Contains(got, "-t 7") {
		t.Fatalf("USB not preferred: %q", got)
	}
}
