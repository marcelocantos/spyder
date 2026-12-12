// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// PackageState is what an Android device says about one installed app.
type PackageState struct {
	Present     bool
	VersionCode string
	// UpdatedAt is when the device last installed or updated the app.
	UpdatedAt time.Time
}

var (
	packageVersionCode = regexp.MustCompile(`(?m)^\s*versionCode=(\d+)`)
	packageUpdated     = regexp.MustCompile(`(?m)^\s*lastUpdateTime=(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)`)
	packageDeviceTZ    = regexp.MustCompile(`(?m)^tz=([+-]\d{4})$`)
)

// AndroidPackageState asks the device about an installed package (🎯T315):
// whether it is there, its versionCode and when the device last updated
// it. The device prints that time in its own zone, so the zone is read
// with it.
func AndroidPackageState(ctx context.Context, id, bundleID string) (PackageState, error) {
	if strings.ContainsAny(bundleID, " '\"`$;&|\\\n") || bundleID == "" {
		return PackageState{}, fmt.Errorf("invalid bundle id %q", bundleID)
	}
	out, stderr, err := androidAdb(ctx, "-s", id, "shell",
		`echo "tz=$(date +%z)"; dumpsys package `+bundleID+` | grep -E "^ *(Package \[|versionCode=|lastUpdateTime=)"; true`)
	if err != nil {
		return PackageState{}, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	return parseAndroidPackageState(string(out), bundleID)
}

func parseAndroidPackageState(out, bundleID string) (PackageState, error) {
	if !strings.Contains(out, "Package ["+bundleID+"]") {
		return PackageState{}, nil
	}
	st := PackageState{Present: true}
	if m := packageVersionCode.FindStringSubmatch(out); m != nil {
		st.VersionCode = m[1]
	}
	if m := packageUpdated.FindStringSubmatch(out); m != nil {
		zone := time.UTC
		if z := packageDeviceTZ.FindStringSubmatch(out); z != nil {
			if t, err := time.Parse("-0700", z[1]); err == nil {
				_, off := t.Zone()
				zone = time.FixedZone(z[1], off)
			}
		}
		t, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], zone)
		if err != nil {
			return PackageState{}, fmt.Errorf("lastUpdateTime %q: %w", m[1], err)
		}
		st.UpdatedAt = t
	}
	return st, nil
}
