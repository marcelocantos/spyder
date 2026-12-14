// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/standing"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

func installedPackage(st device.PackageState) standing.Installed {
	return standing.Installed{Present: st.Present, VersionCode: st.VersionCode, VersionName: st.VersionName, UpdatedAt: st.UpdatedAt.UTC(), APKSHA256: st.APKSHA256, APKPath: st.APKPath}
}

// The query is read-only. Even with no standing order, report exactly
// what this device says, keeping any historical record separate.
func (h *Handler) handleInstalledVersion(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	ref, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	bundle, err := requireString(args, "bundle_id")
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	adapter, platform, id, err := h.resolveArgs(args, ref)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	if id == "" {
		return toolErr("no hardware id for %s", ref)
	}
	var observed standing.Installed
	if platform == "android" {
		ctx = device.AllowWireless(device.WithUnattended(ctx))
		st, e := device.AndroidAPKState(ctx, id, bundle)
		observed, err = installedPackage(st), e
	} else {
		if platform != "ios" {
			return toolErr("installed_version needs an Android device or physical iOS device")
		}
		prober, ok := adapter.(device.AppVersionProber)
		if !ok {
			return toolErr("iOS app version unavailable")
		}
		observed, err = installedIOS(ctx, prober, id, bundle)
	}
	if err != nil {
		return toolErr("installed_version on %s: %v", ref, err)
	}
	result := struct {
		standing.Installed
		DeviceID string       `json:"device_id"`
		Platform string       `json:"platform"`
		BundleID string       `json:"bundle_id"`
		Recorded *ledgerEntry `json:"recorded,omitempty"`
	}{Installed: observed, DeviceID: id, Platform: platform, BundleID: bundle}
	if e, ok := h.ledger.last(id, bundle); ok {
		result.Recorded = &e
	}
	return toolJSON(result)
}

func installedIOS(ctx context.Context, prober device.AppVersionProber, id, bundle string) (standing.Installed, error) {
	v, err := prober.AppVersion(ctx, id, bundle)
	if errors.Is(err, device.ErrAppNotInstalled) {
		return standing.Installed{}, nil
	}
	if err != nil {
		return standing.Installed{}, err
	}
	return standing.Installed{Present: true, VersionCode: v.Build, VersionName: v.Version}, nil
}

// matchStanding is asked only when Android reports the candidate version.
// An APK hash cannot vouch for expansion files. Never let an old reading
// displace an install made while either digest was being computed.
//
// Hashing the APK on the phone and the build on the host is expensive, so
// each answer is remembered (apkMemo) for as long as neither side has
// changed: the device's package update time and version, and the build's
// fingerprint. A failed attempt is not repeated until a backoff ends. With
// no commit and no error, unproven says why the app cannot be shown to be
// this build.
func (h *Handler) matchStanding(ctx context.Context, d standing.DeviceRef, b standing.Build, observed *standing.Installed) (func() error, string, error) {
	if strings.Contains(b.Fingerprint, obbMark) {
		return nil, "the build has expansion (OBB) files, which an APK hash cannot vouch for", nil
	}
	key := apkKey{device: d.ID, bundle: b.BundleID, version: observed.VersionCode, path: observed.APKPath, fingerprint: b.Fingerprint}
	if !observed.UpdatedAt.IsZero() {
		key.updated = observed.UpdatedAt.UnixNano()
	}
	v, ok := h.apkMemo.get(key)
	if !ok {
		v = h.verifyAPK(ctx, d, b, observed)
		if ctx.Err() != nil {
			// Shutting down or cancelled says nothing about the device.
			return nil, "", ctx.Err()
		}
		h.apkMemo.put(key, v)
	}
	if v.err != nil {
		return nil, "", v.err
	}
	*observed = v.installed
	if !v.matched {
		return nil, v.unproven, nil
	}
	before, _ := h.ledger.last(d.ID, b.BundleID)
	entry := ledgerEntry{Device: d.ID, BundleID: b.BundleID, Path: b.Path, BuiltAt: b.BuiltAt, Fingerprint: b.Fingerprint, InstalledAt: v.installed.UpdatedAt, VerifiedSHA256: v.installed.APKSHA256, VerifiedPath: v.installed.APKPath}
	return func() error {
		if h.ledger == nil {
			return errors.New("no build ledger to record the verified APK")
		}
		return h.ledger.reconcile(before, entry)
	}, "", nil
}

// verifyAPK makes the trip to the device and reads the build.
func (h *Handler) verifyAPK(ctx context.Context, d standing.DeviceRef, b standing.Build, observed *standing.Installed) apkVerdict {
	ctx, cancel := context.WithTimeout(ctx, standingProbeTimeout)
	defer cancel()
	st, err := device.AndroidAPKState(ctx, d.ID, b.BundleID)
	if err != nil {
		return apkVerdict{err: err}
	}
	if !st.Present || st.VersionCode != observed.VersionCode || !st.UpdatedAt.Equal(observed.UpdatedAt) || st.APKPath != observed.APKPath {
		return apkVerdict{err: errors.New("the installed app changed during verification")}
	}
	got := installedPackage(st)
	if st.APKSHA256 == "" {
		return apkVerdict{installed: got, unproven: "the installed app is a split install or its APK cannot be read, so it cannot be hashed", retryAfter: apkUnreadableRetry}
	}
	sum, err := h.apkMemo.hostDigest(ctx, b)
	if err != nil {
		return apkVerdict{err: err}
	}
	if err := ctx.Err(); err != nil {
		return apkVerdict{err: err}
	}
	if sum != st.APKSHA256 {
		return apkVerdict{installed: got, unproven: "the installed APK differs from this build's"}
	}
	return apkVerdict{installed: got, matched: true}
}
