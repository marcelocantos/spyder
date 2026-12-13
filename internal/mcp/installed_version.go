// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/standing"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

func installedPackage(st device.PackageState) standing.Installed {
	return standing.Installed{Present: st.Present, VersionCode: st.VersionCode, VersionName: st.VersionName, UpdatedAt: st.UpdatedAt.UTC(), APKSHA256: st.APKSHA256}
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
func (h *Handler) matchStanding(ctx context.Context, d standing.DeviceRef, b standing.Build, observed *standing.Installed) (func() error, error) {
	if strings.Contains(b.Fingerprint, obbMark) {
		return nil, nil
	}
	before, _ := h.ledger.last(d.ID, b.BundleID)
	ctx, cancel := context.WithTimeout(ctx, standingProbeTimeout)
	defer cancel()
	st, err := device.AndroidAPKState(ctx, d.ID, b.BundleID)
	if err != nil {
		return nil, err
	}
	if !st.Present || st.VersionCode != observed.VersionCode || !st.UpdatedAt.Equal(observed.UpdatedAt) {
		return nil, errors.New("the installed app changed during verification")
	}
	*observed = installedPackage(st)
	if st.APKSHA256 == "" {
		return nil, errors.New("cannot verify a split or unreadable APK")
	}
	file, err := os.Open(b.Path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	sum := sha256.New()
	if _, err = io.Copy(sum, file); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	after, err := identifyBuild(b.Path, nil)
	if err != nil || after.Fingerprint != b.Fingerprint {
		return nil, errBuildMoving
	}
	if hex.EncodeToString(sum.Sum(nil)) != st.APKSHA256 {
		return nil, nil
	}
	entry := ledgerEntry{Device: d.ID, BundleID: b.BundleID, Path: b.Path, BuiltAt: b.BuiltAt, Fingerprint: b.Fingerprint, InstalledAt: observed.UpdatedAt, VerifiedSHA256: st.APKSHA256}
	return func() error {
		if h.ledger == nil {
			return errors.New("no build ledger to record the verified APK")
		}
		return h.ledger.reconcile(before, entry)
	}, nil
}
