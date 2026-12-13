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
	out, stderr, err := androidAdb(ctx, "-s", id, "shell", androidPackageScript(bundleID))
	if err != nil {
		return PackageState{}, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	return parseAndroidPackageState(string(out), bundleID)
}

// androidPackageScript asks the package manager whether the package is
// there, then for its details, and says how each question went. The
// script itself always exits 0, so the answer is in what it prints: a
// package manager that did not answer prints pm=fail, and a script cut
// short never prints probe=done. Neither is "not installed".
func androidPackageScript(bundleID string) string {
	return `echo "tz=$(date +%z)"; ` +
		`if list=$(pm list packages ` + bundleID + ` 2>/dev/null); then echo "pm=ok"; echo "$list"; else echo "pm=fail"; fi; ` +
		`dumpsys package ` + bundleID + ` | grep -E "^ *(Package \[|versionCode=|lastUpdateTime=)"; ` +
		`echo "probe=done"`
}

// parseAndroidPackageState reads androidPackageScript's output. It says
// "not installed" only on positive evidence: the package manager
// answered and did not list the package. Anything it cannot read is an
// error, never an absent app: a caller that took a failed probe for an
// uninstalled app would install over it, and again on the next check.
func parseAndroidPackageState(out, bundleID string) (PackageState, error) {
	lines := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		lines[strings.TrimSpace(line)] = true
	}
	if !lines["pm=ok"] || !lines["probe=done"] {
		return PackageState{}, fmt.Errorf("the device did not answer about %s (package manager unavailable or the probe was cut short)", bundleID)
	}
	if !lines["package:"+bundleID] {
		return PackageState{}, nil
	}
	if !strings.Contains(out, "Package ["+bundleID+"]") {
		return PackageState{}, fmt.Errorf("%s is installed but the device did not describe it", bundleID)
	}
	st := PackageState{Present: true}
	if m := packageVersionCode.FindStringSubmatch(out); m != nil {
		st.VersionCode = m[1]
	}
	if st.VersionCode == "" {
		return PackageState{}, fmt.Errorf("%s is installed but the device did not give its versionCode", bundleID)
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
