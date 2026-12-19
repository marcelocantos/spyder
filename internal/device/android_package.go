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
	VersionName string
	APKSHA256   string // only for one intact APK, never a split install
	// APKPath is the package manager's path to the installed APK. Android
	// gives every install its own directory, so a new path means a new
	// install even within the second lastUpdateTime has no finer than.
	APKPath string
	// UpdatedAt is when the device last installed or updated the app.
	UpdatedAt time.Time
}

var (
	packageVersionCode = regexp.MustCompile(`(?m)^\s*versionCode=(\d+)`)
	packageVersionName = regexp.MustCompile(`(?m)^\s*versionName=([^\r\n]+)`)
	packagePath        = regexp.MustCompile(`(?m)^path=(\S.*?)\s*$`)
	packageDigest      = regexp.MustCompile(`(?m)^apk=([0-9a-f]{64})  -\r?$`)
	packageUpdated     = regexp.MustCompile(`(?m)^\s*lastUpdateTime=(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)`)
	packageDeviceTZ    = regexp.MustCompile(`(?m)^tz=([+-]\d{4})$`)
)

// AndroidPackageState asks the device about an installed package (🎯T315):
// whether it is there, its versionCode and when the device last updated
// it. The device prints that time in its own zone, so the zone is read
// with it.
func AndroidPackageState(ctx context.Context, id, bundleID string) (PackageState, error) {
	return androidPackageState(ctx, id, bundleID, false)
}

// PackageState reads the installed version for the shared install gate.
func (a *AndroidAdapter) PackageState(ctx context.Context, id, bundleID string) (PackageState, error) {
	return AndroidPackageState(ctx, id, bundleID)
}

// AndroidAPKState also hashes the one installed APK, if readable. Hashing
// can be expensive, so ordinary order checks use AndroidPackageState.
func AndroidAPKState(ctx context.Context, id, bundleID string) (PackageState, error) {
	return androidPackageState(ctx, id, bundleID, true)
}

func androidPackageState(ctx context.Context, id, bundleID string, digest bool) (PackageState, error) {
	if !validPackageName(bundleID) {
		return PackageState{}, fmt.Errorf("invalid bundle id %q", bundleID)
	}
	script := androidPackageScript(bundleID)
	if digest {
		script = androidAPKScript(bundleID)
	}
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", script)
	if err != nil {
		return PackageState{}, fmt.Errorf("adb: %w: %s", err, truncate(string(stderr), 160))
	}
	st, err := parseAndroidPackageState(string(out), bundleID)
	if err == nil && digest && st.Present {
		if m := packageDigest.FindAllStringSubmatch(string(out), -1); len(m) == 1 {
			st.APKSHA256 = m[0][1]
		}
	}
	return st, err
}

// androidPackageScript asks the package manager whether the package is
// there, then for its details, and says how each question went. The
// script itself always exits 0, so the answer is in what it prints: a
// package manager that did not answer prints pm=fail, and a script cut
// short never prints probe=done. Neither is "not installed".
func androidPackageScript(bundleID string) string {
	return `echo "tz=$(date +%z)"; ` +
		`if list=$(pm list packages ` + bundleID + ` 2>/dev/null); then echo "pm=ok"; echo "$list"; else echo "pm=fail"; fi; ` +
		`echo "path=$(pm path ` + bundleID + ` 2>/dev/null)"; ` +
		`dumpsys package ` + bundleID + ` | grep -E "^ *(Package \[|versionCode=|versionName=|lastUpdateTime=)"; ` +
		`echo "probe=done"`
}

// Bracket both metadata and hash with the package manager's path. A
// replacement during the read invalidates the observation. A split
// install has several lines and cannot be proved by hashing base.apk.
func androidAPKScript(pkg string) string {
	return `before=$(pm path ` + pkg + ` 2>/dev/null); ` + androidPackageScript(pkg) +
		`; sum=""; case "$before" in package:/*.apk) if [ "$(echo "$before" | wc -l)" -eq 1 ]; then ` +
		`sum=$(sha256sum < "${before#package:}" 2>/dev/null) || sum=""; fi;; esac; ` +
		`[ "$before" = "$(pm path ` + pkg + ` 2>/dev/null)" ] || exit 1; echo "apk=$sum"`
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
	tz := packageDeviceTZ.FindStringSubmatch(out)
	path := packagePath.FindStringSubmatch(out)
	_, out, found := strings.Cut(out, "Package ["+bundleID+"]")
	if !found {
		return PackageState{}, fmt.Errorf("%s is installed but the device did not describe it", bundleID)
	}
	out, _, _ = strings.Cut(out, "Package [")
	st := PackageState{Present: true}
	if path != nil {
		st.APKPath = path[1]
	}
	if m := packageVersionName.FindStringSubmatch(out); m != nil {
		st.VersionName = strings.TrimSpace(m[1])
	}
	if m := packageVersionCode.FindStringSubmatch(out); m != nil {
		st.VersionCode = m[1]
	}
	if st.VersionCode == "" {
		return PackageState{}, fmt.Errorf("%s is installed but the device did not give its versionCode", bundleID)
	}
	if m := packageUpdated.FindStringSubmatch(out); m != nil {
		zone := time.UTC
		if z := tz; z != nil {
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
