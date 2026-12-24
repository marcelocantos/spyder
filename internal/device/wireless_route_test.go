// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/testhome"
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
	t.Setenv("ADB_SERVER_SOCKET", "tcp:127.0.0.1:1")
	testhome.Data(t, dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	l := &wirelessLab{t: t, dir: dir}
	// The phone is a shell script, and every command is a few forks. A
	// parallel run of the whole suite can starve it of more than the 3 s a
	// real adb gets; that is the lab's load, not the code's behaviour.
	t.Cleanup(adbserver.SetCommandTimeoutForTest(20 * time.Second))
	l.write("lsof", "#!/bin/sh\necho 42\n", 0700)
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
	l.write("dumpsys", "#!/bin/sh\n[ \"$1\" = user ] && printf 'Users:\\n  UserInfo{0:Owner:4c13}\\n    Effective restrictions:\\n      none\\n'\n", 0o700)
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
// recycle in between is refused without an unverified cleanup.
func TestWirelessReverseProvenAround(t *testing.T) {
	l := newWirelessLab(t)
	l.enroll()
	defer SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		err := exec.CommandContext(ctx, "adb", args...).Run()
		return nil, nil, err
	})()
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

func TestWirelessReverseCleanupOwnership(t *testing.T) {
	for _, mode := range []string{"success", "conflict", "lost proof", "changed mapping", "changed server", "lost proof on removal"} {
		t.Run(mode, func(t *testing.T) {
			l := newWirelessLab(t)
			l.enroll()
			ctx, cancel := context.WithCancel(wirelessCtx(t))
			defer cancel()
			removals := 0
			defer SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
				if args[0] != "-t" || args[1] != "7" || args[2] != "reverse" || !Unattended(ctx) || !WirelessAllowed(ctx) {
					t.Fatalf("unscoped: %v", args)
				}
				switch args[3] {
				case "--no-rebind":
					if mode == "lost proof" || mode == "conflict" {
						l.write("t7", "OTHER", 0600)
					}
					if mode == "conflict" {
						return nil, nil, errors.New("already mapped")
					}
				case "--list":
					if mode == "changed mapping" {
						return []byte("UsbFfs tcp:4567 tcp:9\n"), nil, nil
					}
					return []byte("UsbFfs tcp:4567 tcp:4567\n"), nil, nil
				case "--remove":
					if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || !InStage(ctx) {
						t.Fatal("cleanup unbounded or cancelled")
					}
					removals++
					if mode == "lost proof on removal" {
						l.write("t7", "OTHER", 0600)
					}
				default:
					t.Fatal(args)
				}
				return nil, nil, nil
			})()
			var undo func() error
			err := Mutate(ctx, "PHONE", "launch", func(context.Context) error { return nil }, func(ctx context.Context) (Staged, error) {
				var err error
				undo, err = AcquireReverseTCP(ctx, "PHONE", 4567)
				return Staged{}, err
			})
			cancel()
			if mode == "lost proof" || mode == "conflict" {
				if !errors.Is(err, adbserver.ErrIdentity) || undo != nil || removals != 0 {
					t.Fatalf("ownership after failure: %v, removed %d", err, removals)
				}
			} else {
				if err != nil || undo == nil {
					t.Fatal(err)
				}
				if mode == "changed server" {
					l.write("lsof", "#!/bin/sh\necho 43\n", 0700)
				}
				err = undo()
				_ = undo()
				want := 0
				if mode == "success" || mode == "lost proof on removal" {
					want = 1
				}
				if (err == nil) != (mode == "success") || removals != want {
					t.Fatalf("cleanup: %v, removed %d", err, removals)
				}
			}
			if log := l.read("adb.log"); strings.Contains(log, "reverse --remove") {
				t.Fatalf("raw rollback: %s", log)
			}
		})
	}
}

func TestWirelessStagingRollback(t *testing.T) {
	for _, mode := range []string{"refusal", "cancel", "cleanup fails", "identity"} {
		t.Run(mode, func(t *testing.T) {
			l := newWirelessLab(t)
			l.enroll()
			l.write("app.apk", "APK", 0600)
			ctx, cancel := context.WithCancel(wirelessCtx(t))
			defer cancel()
			if mode == "cleanup fails" {
				l.write("rm", "#!/bin/sh\nexit 1\n", 0700)
			}
			refused := errors.New("owner returned")
			guard := func(ctx context.Context) error {
				if Operation(ctx) == "install" {
					if mode == "cancel" {
						cancel()
						return nil
					}
					if mode == "identity" {
						l.write("t7", "OTHER", 0600)
						return nil
					}
					return refused
				}
				return nil
			}
			err := InstallGuarded(ctx, t.Context(), NewAndroidAdapter(), "PHONE", filepath.Join(l.dir, "app.apk"), guard)
			want := refused
			if mode == "cancel" {
				want = context.Canceled
			}
			if mode == "identity" {
				want = adbserver.ErrIdentity
			}
			files, _ := filepath.Glob(filepath.Join(l.dir, "dev/PHONE/spyder-*.apk"))
			if !errors.Is(err, want) || l.read("dev/PHONE/pm.log") != "" {
				t.Fatalf("install result: %v", err)
			}
			if mode == "cleanup fails" || mode == "identity" {
				if !strings.Contains(err.Error(), "cleanup of ") || len(files) != 1 {
					t.Fatalf("unreported cleanup: %v, %v", err, files)
				}
			} else if len(files) != 0 || !strings.Contains(l.read("adb.log"), "esac; rm -f /data/local/tmp/spyder-") {
				t.Fatalf("cleanup: %v, %v", err, files)
			}
		})
	}
}

func TestWirelessPendingReadsScopedAndCancellable(t *testing.T) {
	l := newWirelessLab(t)
	l.enroll()
	ad := NewAndroidAdapter()
	ctx, cancel := context.WithCancel(wirelessCtx(t))
	defer cancel()
	var calls int
	defer SetAndroidAdbForTest(func(c context.Context, args ...string) ([]byte, []byte, error) {
		calls++
		if !Unattended(c) || !WirelessAllowed(c) || len(args) != 4 || args[0] != "-t" || args[1] != "7" || args[2] != "shell" || !strings.Contains(args[3], adbserver.IdentityMismatch) {
			t.Fatalf("unguarded read: %v", args)
		}
		switch {
		case strings.Contains(args[3], "pm list packages com.example.app"):
			return []byte("pm=ok\npackage:com.example.app\nPackage [com.example.app]\nversionCode=3\nprobe=done\n"), nil, nil
		case strings.HasSuffix(args[3], "cmd package list packages -U com.example.app"):
			return []byte("package:com.example.app uid:10123\n"), nil, nil
		case strings.Contains(args[3], "logcat -b crash") && strings.HasSuffix(args[3], "--uid=10123"):
			cancel()
			return nil, nil, c.Err()
		default:
			t.Fatalf("unexpected read: %v", args)
		}
		return nil, nil, nil
	})()
	exe, ok, err := ResolveExecutableContext(ctx, ad, "PHONE", "com.example.app")
	if err != nil || !ok || exe != "com.example.app" {
		t.Fatal(exe, ok, err)
	}
	if _, err := CrashesContext(ctx, ad, "PHONE", time.Now(), exe); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, _, err := ResolveExecutableContext(ctx, ad, "PHONE", exe); !errors.Is(err, context.Canceled) || calls != 3 {
		t.Fatalf("after cancellation: %v, calls=%d", err, calls)
	}
}

func TestWirelessCleanupAfterSuccessfulInstallIsNotInstallFailure(t *testing.T) {
	l := newWirelessLab(t)
	l.enroll()
	l.write("app.apk", "APK", 0600)
	l.write("rm", "#!/bin/sh\nexit 1\n", 0700)
	err := InstallGuarded(wirelessCtx(t), t.Context(), NewAndroidAdapter(), "PHONE", filepath.Join(l.dir, "app.apk"), func(context.Context) error { return nil })
	if !errors.Is(err, ErrInstalledCleanup) || strings.Count(l.read("dev/PHONE/pm.log"), "pm install") != 1 {
		t.Fatalf("lost installation outcome: %v", err)
	}
}

func TestWirelessInstalledAPKProof(t *testing.T) {
	l := newWirelessLab(t)
	l.enroll()
	ctx := wirelessCtx(t)
	const pkg = "com.example.app"
	l.write("pm", `#!/bin/sh
case "$1" in
    list) echo "package:com.example.app";;
    path) cat "$LAB/dev/$DEV/paths";;
esac
`, 0700)
	l.write("dumpsys", `#!/bin/sh
echo 'Package [other.app]'
echo '    versionCode=99'
echo 'Package [com.example.app]'
echo '    versionCode=7'
echo '    versionName=release candidate'
`, 0700)
	l.write("dev/PHONE/base.apk", "abc", 0600)
	base := "package:" + filepath.Join(l.dir, "dev/PHONE/base.apk") + "\n"
	l.write("dev/PHONE/paths", base, 0600)
	st, err := AndroidAPKState(ctx, "PHONE", pkg)
	if err != nil || st.VersionCode != "7" || st.VersionName != "release candidate" || st.APKSHA256 != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("guarded APK read: %+v %v", st, err)
	}
	l.write("dev/PHONE/paths", base+"package:/split.apk\n", 0600)
	if st, err := AndroidAPKState(ctx, "PHONE", pkg); err != nil || !st.Present || st.APKSHA256 != "" {
		t.Fatalf("split: %+v %v", st, err)
	}
	for _, line := range strings.Split(l.read("adb.log"), "\n") {
		if strings.Contains(line, "pm path") && (!strings.HasPrefix(line, "-t 7 shell ") || !strings.Contains(line, adbserver.IdentityMismatch)) {
			t.Fatalf("unguarded read: %s", line)
		}
	}
	if allowedProbe([]string{"shell", androidAPKScript(pkg) + "; echo extra"}) {
		t.Fatal("accepted an extended script")
	}
	l.write("t7", "OTHER", 0600)
	if _, err := AndroidAPKState(ctx, "PHONE", pkg); err == nil {
		t.Fatal("accepted a recycled transport")
	}
}
