// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package logcatbuf

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

func liveAdb(ctx context.Context, args ...string) ([]byte, error) {
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "adb", args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("%w: %s", err, errb.String())
	}
	return out.Bytes(), nil
}

// TestApply_Live shrinks a real device's buffer to 1 MiB and checks that
// Apply grows it back (to the build's cap, when that is lower). With
// SPYDER_LIVE_LOGCAT_REBOOT=1 it then reboots the device, checks the boot
// id changed and the buffer fell back to the build default, and that Apply
// grows it again: the per-boot re-apply the daemon does.
func TestApply_Live(t *testing.T) {
	serial := os.Getenv("SPYDER_LIVE_ANDROID_SERIAL")
	if serial == "" {
		t.Skip("set SPYDER_LIVE_ANDROID_SERIAL=<serial> of a USB-attached Android device")
	}
	ctx := context.Background()
	boot, err := BootID(ctx, liveAdb, serial)
	if err != nil {
		t.Fatal(err)
	}
	const small = 1 << 20
	if _, err := liveAdb(ctx, "-s", serial, "logcat", "-G", SizeArg(small)); err != nil {
		t.Fatal(err)
	}
	st := Apply(ctx, liveAdb, serial, boot, DefaultBytes, time.Now())
	t.Logf("applied: %+v", st)
	if st.Error != "" || !st.Changed || st.SizeBytes <= small {
		t.Fatalf("the buffer was not grown: %+v", st)
	}
	if st.SizeBytes < DefaultBytes && st.Note == "" {
		t.Errorf("a build cap below the asked size must come with logcat's note: %+v", st)
	}

	if os.Getenv("SPYDER_LIVE_LOGCAT_REBOOT") == "" {
		t.Log("set SPYDER_LIVE_LOGCAT_REBOOT=1 to also check the re-apply after a reboot")
		return
	}
	// A reboot takes down the link its reply would come back on, so an
	// error here says nothing. The boot id below says whether it happened.
	if _, err := liveAdb(ctx, "-s", serial, "reboot"); err != nil {
		t.Logf("adb reboot: %v", err)
	}
	wctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	if _, err := liveAdb(wctx, "-s", serial, "wait-for-device"); err != nil {
		t.Fatal(err)
	}
	var boot2 string
	for wctx.Err() == nil {
		out, _ := liveAdb(wctx, "-s", serial, "shell", "getprop sys.boot_completed")
		if bytes.Equal(bytes.TrimSpace(out), []byte("1")) {
			// The old boot can still answer for a moment after the command.
			if boot2, err = BootID(wctx, liveAdb, serial); err == nil && boot2 != boot {
				break
			}
		}
		time.Sleep(2 * time.Second)
	}
	if boot2 == "" || boot2 == boot {
		t.Fatalf("boot id after reboot: %q (before %q)", boot2, boot)
	}
	after, err := mainSize(wctx, liveAdb, serial)
	t.Logf("after reboot: boot %s, main buffer %d bytes", boot2, after)
	if err != nil {
		t.Fatal(err)
	}
	st = Apply(wctx, liveAdb, serial, boot2, DefaultBytes, time.Now())
	t.Logf("re-applied: %+v", st)
	if st.Error != "" || st.BootID != boot2 || st.SizeBytes < after || (st.SizeBytes < DefaultBytes && st.Note == "") {
		t.Fatalf("not re-applied after the reboot: %+v", st)
	}
}
