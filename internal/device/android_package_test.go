// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"testing"
	"time"
)

func TestParseAndroidPackageState(t *testing.T) {
	out := "tz=+1100\n  Package [com.canticode.orthograph] (d2830ec):\n    versionCode=1 minSdk=33 targetSdk=36\n    lastUpdateTime=2026-12-13 08:17:17\n"
	st, err := parseAndroidPackageState(out, "com.canticode.orthograph")
	if err != nil || !st.Present || st.VersionCode != "1" {
		t.Fatalf("st=%+v err=%v", st, err)
	}
	if want := time.Date(2026, 12, 12, 21, 17, 17, 0, time.UTC); !st.UpdatedAt.Equal(want) {
		t.Fatalf("UpdatedAt = %v, want %v", st.UpdatedAt.UTC(), want)
	}
	if st, _ := parseAndroidPackageState("tz=+1100\n", "com.canticode.orthograph"); st.Present {
		t.Fatal("absent package reported present")
	}
}
