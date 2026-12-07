// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package logcatbuf

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseMainSize(t *testing.T) {
	for _, c := range []struct {
		out  string
		want int64
	}{
		// Captured from the Pixel Tablet, the Galaxy A23 and an older build.
		{"main: ring buffer is 256 KiB (255 KiB consumed, 1000 KiB readable), max entry is 5120 B, max payload is 4068 B\nsystem: ring buffer is 256 KiB", 256 << 10},
		{"main: ring buffer is 5 MiB (4 MiB consumed, 34 MiB readable), max entry is 5120 B", 5 << 20},
		{"main: ring buffer is 256Kb (63Kb consumed), max entry is 5120b, max payload is 4076b", 256 << 10},
		{"main: ring buffer is 16 MiB (5 MiB consumed, 16 MiB readable)", 16 << 20},
	} {
		got, err := ParseMainSize(c.out)
		if err != nil || got != c.want {
			t.Errorf("ParseMainSize(%q) = %d, %v; want %d", c.out, got, err, c.want)
		}
	}
	if _, err := ParseMainSize("logcat: unknown option"); err == nil {
		t.Error("want an error without a main buffer line")
	}
}

func TestSizes(t *testing.T) {
	if SizeArg(16<<20) != "16M" || SizeArg(512<<10) != "512K" {
		t.Fatal(SizeArg(16<<20), SizeArg(512<<10))
	}
	if n, err := ParseSize("32m"); err != nil || n != 32<<20 {
		t.Fatal(n, err)
	}
	if _, err := ParseSize("off"); err == nil {
		t.Fatal("want an error for a non-size")
	}
}

// fakeLogd answers logcat -g / -G like a device whose builds cap the size
// at capBytes and refuse persist.logd.size.
type fakeLogd struct {
	size, capBytes int64
	calls          []string
	failG          bool
}

func (f *fakeLogd) adb(_ context.Context, args ...string) ([]byte, error) {
	cmd := strings.Join(args[2:], " ")
	f.calls = append(f.calls, cmd)
	switch {
	case cmd == "logcat -b main -g":
		return []byte("main: ring buffer is " + SizeArg(f.size) + "iB (1 MiB consumed)\n"), nil
	case strings.HasPrefix(cmd, "logcat -G "):
		if f.failG {
			return nil, errors.New("exit status 1: failed to set")
		}
		want, _ := ParseSize(strings.TrimPrefix(cmd, "logcat -G "))
		if f.capBytes > 0 && want > f.capBytes {
			f.size = f.capBytes // logcat says so on stderr only
			return nil, nil
		}
		f.size = want
		return nil, nil
	case strings.HasPrefix(cmd, "shell setprop"):
		return nil, errors.New("exit status 1: Failed to set property")
	}
	return nil, errors.New("unexpected " + cmd)
}

func TestApply(t *testing.T) {
	now := time.Now()
	f := &fakeLogd{size: 256 << 10}
	st := Apply(context.Background(), f.adb, "X", "boot-1", DefaultBytes, now)
	if !st.Changed || st.SizeBytes != DefaultBytes || st.Persisted || st.Error != "" || st.BootID != "boot-1" {
		t.Fatalf("grow: %+v", st)
	}

	// A capped build: the size it got is reported, with logcat's note.
	f = &fakeLogd{size: 256 << 10, capBytes: 5 << 20}
	st = Apply(context.Background(), f.adb, "X", "b", DefaultBytes, now)
	if st.SizeBytes != 5<<20 || !st.Changed || !strings.Contains(st.Note, "caps the main buffer at 5M") {
		t.Fatalf("capped: %+v", st)
	}

	// After a reboot on that build the default is already the cap: logcat
	// -G runs but nothing grows, and that is not reported as a change.
	f = &fakeLogd{size: 5 << 20, capBytes: 5 << 20}
	st = Apply(context.Background(), f.adb, "X", "b", DefaultBytes, now)
	if st.Changed || st.SizeBytes != 5<<20 || st.Note == "" || st.Error != "" {
		t.Fatalf("capped, at the cap already: %+v", st)
	}

	// Already large: nothing is changed, and it is never shrunk.
	f = &fakeLogd{size: 64 << 20}
	st = Apply(context.Background(), f.adb, "X", "b", DefaultBytes, now)
	if st.Changed || st.SizeBytes != 64<<20 || len(f.calls) != 1 {
		t.Fatalf("already large: %+v calls %v", st, f.calls)
	}

	f = &fakeLogd{size: 256 << 10, failG: true}
	st = Apply(context.Background(), f.adb, "X", "b", DefaultBytes, now)
	if st.Error == "" || st.Changed {
		t.Fatalf("failure must be reported: %+v", st)
	}
}
