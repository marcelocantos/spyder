// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"testing"
	"time"
)

func TestParseAndroidPackageState(t *testing.T) {
	const pkg = "com.canticode.orthograph"
	out := "tz=+1100\npm=ok\npackage:com.canticode.orthograph\n  Package [com.canticode.orthograph] (d2830ec):\n    versionCode=1 minSdk=33 targetSdk=36\n    lastUpdateTime=2026-12-13 08:17:17\nprobe=done\n"
	st, err := parseAndroidPackageState(out, pkg)
	if err != nil || !st.Present || st.VersionCode != "1" {
		t.Fatalf("st=%+v err=%v", st, err)
	}
	if want := time.Date(2026, 12, 12, 21, 17, 17, 0, time.UTC); !st.UpdatedAt.Equal(want) {
		t.Fatalf("UpdatedAt = %v, want %v", st.UpdatedAt.UTC(), want)
	}
	// Absent, on the package manager's word.
	if st, err := parseAndroidPackageState("tz=+1100\npm=ok\nprobe=done\n", pkg); err != nil || st.Present {
		t.Fatalf("absent package: st=%+v err=%v", st, err)
	}
	// A package whose name merely contains the one asked about is not it.
	if st, err := parseAndroidPackageState("tz=+1100\npm=ok\npackage:com.canticode.orthograph.debug\nprobe=done\n", pkg); err != nil || st.Present {
		t.Fatalf("a longer package name counted: st=%+v err=%v", st, err)
	}
}

// Round 2, P1.6: a probe that failed or could not be read is an error,
// never "not installed". Read as absent, it made an order install over
// the app, and again on every check.
func TestAFailedPackageProbeIsNotAnAbsentApp(t *testing.T) {
	const pkg = "com.canticode.orthograph"
	for name, out := range map[string]string{
		"nothing came back":                     "",
		"the old script's output for a failure": "tz=+1100\n",
		"the package manager did not answer":    "tz=+1100\npm=fail\nprobe=done\n",
		"cut short before the end":              "tz=+1100\npm=ok\npackage:" + pkg + "\n",
		"listed but not described":              "tz=+1100\npm=ok\npackage:" + pkg + "\nprobe=done\n",
		"described without a versionCode":       "tz=+1100\npm=ok\npackage:" + pkg + "\n  Package [" + pkg + "] (1):\nprobe=done\n",
	} {
		st, err := parseAndroidPackageState(out, pkg)
		if err == nil {
			t.Errorf("%s: read as %+v, want an error", name, st)
		}
	}
}
