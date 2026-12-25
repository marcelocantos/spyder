// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package paths computes central storage paths for spyder data.
// Persistent state lives under ~/.spyder/ unless SPYDER_DATA_DIR overrides it.
package paths

import (
	"os"
	"path/filepath"
)

// DataDirEnv overrides Spyder state without moving the user's home or
// changing authentication keys used by child tools such as adb.
const DataDirEnv = "SPYDER_DATA_DIR"

// Base returns SPYDER_DATA_DIR when set, otherwise ~/.spyder.
func Base() string {
	if dir := os.Getenv(DataDirEnv); dir != "" {
		return filepath.Clean(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".spyder"
	}
	return filepath.Join(home, ".spyder")
}

// InventoryPath returns the device inventory JSON file path.
func InventoryPath() string {
	return filepath.Join(Base(), "inventory.json")
}

// RunsBase returns the root directory for run-artefact bundles
// (~/.spyder/runs). Each reservation owns a subdirectory under this
// path containing a manifest.json plus captured screenshots, logs,
// recordings, and crash reports.
func RunsBase() string {
	return filepath.Join(Base(), "runs")
}

// RunsArchiveBase returns the directory holding verified run archives
// (~/.spyder/archive/runs): <run-id>.tar.zst, <run-id>.manifest.json
// and index.jsonl (🎯T166). Archives are never deleted by spyder.
func RunsArchiveBase() string {
	return filepath.Join(Base(), "archive", "runs")
}

// BaselinesBase returns the root directory for the visual-regression
// baseline store (~/.spyder/baselines). Baselines are organised as
// <suite>/<variant>/<case>.{png,manifest.json}.
func BaselinesBase() string {
	return filepath.Join(Base(), "baselines")
}

// PoolConfigPath returns the path to the sim/emu pool catalogue
// (~/.spyder/pool.yaml).
func PoolConfigPath() string {
	return filepath.Join(Base(), "pool.yaml")
}

// ScreenshotsBase returns the default directory for screenshot files
// (~/.spyder/screenshots). Screenshot verbs write here when the caller
// asks for neither an explicit path nor an inline image (🎯T114).
func ScreenshotsBase() string {
	return filepath.Join(Base(), "screenshots")
}

// USBSpeedPath returns the USB link-speed ceiling store
// (~/.spyder/usb-speed.json). Highest observed kUSBDeviceSpeed per
// physical-device serial; ratchets up only (🎯T131.1).
func USBSpeedPath() string {
	return filepath.Join(Base(), "usb-speed.json")
}

// ListenAddrPath returns the last successful loopback serve bind
// (~/.spyder/listen-addr). A restart without SPYDER_ADDR or --addr
// reuses it (🎯T103). A LAN bind is never remembered: it lasts for the
// run that asked for it (🎯T290).
func ListenAddrPath() string {
	return filepath.Join(Base(), "listen-addr")
}

// ShipAuditBase returns the ship/fastlane audit root
// (~/.spyder/ship-audit). JSONL, daily markdown, and run logs /
// reflection stubs live here (🎯T133.6).
func ShipAuditBase() string {
	return filepath.Join(Base(), "ship-audit")
}

// VerifyDir returns the Verify state directory (~/.spyder/verify). It holds
// the index of finished runs retained for owner review (🎯T149.1).
func VerifyDir() string {
	return filepath.Join(Base(), "verify")
}

// ReviewDir returns the review mode directory (~/.spyder/review): its runs
// (review.db), the pictures its checks took, and the reviewer's review.json.
func ReviewDir() string {
	return filepath.Join(Base(), "review")
}

// BatteryDir returns the fleet battery-history store
// (~/.spyder/battery). Daily JSONL files lived here until 🎯T347 moved
// the history into ~/.spyder/telemetry.db; the daemon imports and renames it.
func BatteryDir() string {
	return filepath.Join(Base(), "battery")
}

// CapturesBase is the root for durable diagnostic captures
// (~/.spyder/captures). Each capture owns a subdirectory.
func CapturesBase() string {
	return filepath.Join(Base(), "captures")
}

// CaptureDir returns the directory for one capture id. id must be a
// single path segment; callers use the session id, which is hex.
func CaptureDir(id string) string {
	return filepath.Join(CapturesBase(), filepath.Base(id))
}

// PigeonDir holds the daemon's pigeon backend state (~/.spyder/pigeon):
// its long-term identity and the bound players' pairing records (🎯T93.2).
func PigeonDir() string {
	return filepath.Join(Base(), "pigeon")
}

// AndroidDevBuildsBase returns the store of published Android development
// builds (~/.spyder/builds/android), one directory per package (🎯T345).
func AndroidDevBuildsBase() string {
	return filepath.Join(Base(), "builds", "android")
}
