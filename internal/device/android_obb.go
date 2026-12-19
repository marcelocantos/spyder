// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/marcelocantos/spyder/internal/androidobb"
)

// APKIdentity is what the APK's manifest says about the package.
type APKIdentity struct {
	Package         string
	VersionCode     string // Low 32 bits, used in expansion file names.
	LongVersionCode string // Full version, as reported by Android's package manager.
}

// readAPKIdentity is ReadAPKIdentity; tests replace it.
var readAPKIdentity = ReadAPKIdentity

// ReadAPKIdentity returns the package name and versionCode of an APK.
func ReadAPKIdentity(apkPath string) (APKIdentity, error) {
	aapt, err := findAapt()
	if err != nil {
		return APKIdentity{}, err
	}
	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command(aapt, "dump", "xmltree", apkPath, "AndroidManifest.xml")
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return APKIdentity{}, fmt.Errorf("aapt dump xmltree: %v: %s", err, truncate(errBuf.String(), 200))
	}
	return parseAPKManifest(outBuf.String())
}

// Badging omits versionCodeMajor. Read the root manifest attributes by
// resource ID, so the names are independent of the namespace prefix.
func parseAPKManifest(out string) (APKIdentity, error) {
	const versionCodeID, versionCodeMajorID = "(0x0101021b)", "(0x01010577)"
	var id APKIdentity
	var low, major uint64
	var inManifest bool
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if !inManifest {
			inManifest = strings.HasPrefix(line, "E: manifest ")
			continue
		}
		if !strings.HasPrefix(line, "A: ") {
			break // child elements do not describe the installed package
		}
		key, val, _ := strings.Cut(line, "=")
		switch {
		case key == "A: package":
			quoted, _ := strings.CutPrefix(val, `"`)
			id.Package, _, _ = strings.Cut(quoted, `"`)
		case strings.HasSuffix(key, versionCodeID), strings.HasSuffix(key, versionCodeMajorID):
			text, ok := strings.CutPrefix(val, "(type 0x10)")
			if !ok {
				text, ok = strings.CutPrefix(val, "(type 0x11)")
			}
			n, err := strconv.ParseUint(text, 0, 32)
			if !ok || err != nil {
				return APKIdentity{}, fmt.Errorf("invalid Android manifest version: %s", line)
			}
			if strings.HasSuffix(key, versionCodeMajorID) {
				major = n
			} else {
				low = n
				id.VersionCode = strconv.FormatUint(n, 10)
			}
		}
	}
	if !validPackageName(id.Package) {
		return APKIdentity{}, errors.New("package name not found in aapt output")
	}
	id.LongVersionCode = strconv.FormatUint(major<<32|low, 10)
	return id, nil
}

// findAapt prefers aapt on PATH, then the newest build-tools in the
// Android SDK. The LaunchAgent daemon's PATH may not include the SDK.
func findAapt() (string, error) {
	if p, err := exec.LookPath("aapt"); err == nil {
		return p, nil
	}
	var roots []string
	for _, env := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if v := os.Getenv(env); v != "" {
			roots = append(roots, v)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, "Library", "Android", "sdk"))
	}
	for _, root := range roots {
		matches, _ := filepath.Glob(filepath.Join(root, "build-tools", "*", "aapt"))
		if len(matches) == 0 {
			continue
		}
		// Version directories sort lexically within a major; good enough
		// to pick the newest of 34.0.0 … 37.0.0.
		sort.Strings(matches)
		return matches[len(matches)-1], nil
	}
	return "", errors.New("aapt not found on PATH or in the Android SDK build-tools (install build-tools)")
}

// ExpansionParts returns the OBB files that go with apkPath: the
// explicit list when one is given, otherwise the ones Unity wrote
// beside the APK.
func ExpansionParts(apkPath string, explicit []string) ([]androidobb.File, error) {
	if len(explicit) > 0 {
		return androidobb.FromList(explicit)
	}
	return androidobb.Siblings(apkPath), nil
}

// InstallExpansion pushes an app's OBB files to where Android reads
// them (🎯T197) and removes that slot's files left by other
// versionCodes. It returns the device paths written. It never
// uninstalls anything: a failed push leaves the app and its data as
// they were.
func (a *AndroidAdapter) InstallExpansion(ctx context.Context, id, apkPath string, files []androidobb.File) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	ident, err := readAPKIdentity(apkPath)
	if err != nil {
		return nil, fmt.Errorf("read package and versionCode from %s: %w", filepath.Base(apkPath), err)
	}
	if ident.VersionCode == "" {
		return nil, fmt.Errorf("no versionCode in %s", filepath.Base(apkPath))
	}
	if _, err := strconv.ParseUint(ident.VersionCode, 10, 64); err != nil || !validPackageName(ident.Package) {
		return nil, fmt.Errorf("invalid APK identity")
	}
	dir := androidobb.DeviceDir(ident.Package)
	if _, stderr, err := mutatingAdb(ctx, "OBB directory", "-s", id, "shell", "mkdir", "-p", dir); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w %s", dir, err, truncate(string(stderr), 200))
	}
	var written []string
	for _, f := range files {
		remote := androidobb.DevicePath(f.Kind, ident.Package, ident.VersionCode)
		out, stderr, err := mutatingAdb(ctx, "OBB push", "-s", id, "push", f.Local, remote)
		if err != nil {
			combined := string(stderr) + " " + string(out)
			if isAndroidDeviceNotConnected(combined) {
				return written, fmt.Errorf("device not connected: %s", id)
			}
			return written, fmt.Errorf("adb push %s: %w %s", filepath.Base(f.Local), err, truncate(combined, 300))
		}
		written = append(written, remote)
	}
	return written, removeStaleExpansions(ctx, id, ident, files)
}

// removeStaleExpansions deletes OBBs for the same slots at other
// versionCodes. Android only reads the current one; each stale file is
// hundreds of megabytes. Best-effort.
func removeStaleExpansions(ctx context.Context, id string, ident APKIdentity, files []androidobb.File) error {
	dir := androidobb.DeviceDir(ident.Package)
	out, _, err := adbProbe(ctx, "-s", id, "shell", "ls", dir)
	if err != nil {
		return ctx.Err()
	}
	keep := map[string]bool{}
	kinds := map[androidobb.Kind]bool{}
	for _, f := range files {
		keep[filepath.Base(androidobb.DevicePath(f.Kind, ident.Package, ident.VersionCode))] = true
		kinds[f.Kind] = true
	}
	for _, name := range strings.Fields(string(out)) {
		if keep[name] || !strings.HasSuffix(name, "."+ident.Package+".obb") {
			continue
		}
		kind, _, _ := strings.Cut(name, ".")
		if !kinds[androidobb.Kind(kind)] {
			continue
		}
		version := strings.TrimSuffix(strings.TrimPrefix(name, kind+"."), "."+ident.Package+".obb")
		if _, err := strconv.ParseUint(version, 10, 64); err != nil {
			continue
		}
		if _, _, err := mutatingAdb(ctx, "stale OBB removal", "-s", id, "shell", "rm", "-f", dir+"/"+name); err != nil && Unattended(ctx) {
			return err
		}
	}
	return nil
}
