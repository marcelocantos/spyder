// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/paths"
)

// parityFrameName is the file the player writes for parity_seq (player
// PlayerRender.cpp, 🎯T204.7).
func parityFrameName(seq int) string {
	return fmt.Sprintf("player_%d.png", seq)
}

// parityContainerPath is where a player launched with parity_seq writes
// its frame, relative to its app container: Android's data directory
// (files/), iOS's app home (Documents/). Desktop writes under the SDL pref
// path instead (desktopParityDir); "" there.
func parityContainerPath(platform string, seq int) string {
	switch platform {
	case "android":
		return "files/parity/" + parityFrameName(seq)
	case "ios":
		return "Documents/parity/" + parityFrameName(seq)
	}
	return ""
}

// desktopParityDir is the desktop player's SDL pref path parity directory
// (SDL_GetPrefPath("squz", "spyder-player") on macOS).
func desktopParityDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "squz", "spyder-player", "parity")
}

type pullParityFrameResult struct {
	Device   string `json:"device"`
	Platform string `json:"platform"`
	Seq      int    `json:"seq"`
	From     string `json:"from"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
}

// handlePullParityFrame copies the PNG a player launched with parity_seq
// wrote for that frame out of its container to the host (ge 🎯T204.8).
func (h *Handler) handlePullParityFrame(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	seq, err := requireInt(args, "seq")
	if err != nil {
		return toolErr("pull_parity_frame: %v", err)
	}
	if seq < 0 {
		return toolErr("pull_parity_frame: seq must be >= 0")
	}
	h.mu.Lock()
	adapter, platform, id, err := h.resolveAdapter(dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	dest := optString(args, "out")
	if dest == "" {
		dest = filepath.Join(paths.Base(), "parity", safeFileComponent(id), parityFrameName(seq))
	}
	bundleID := optString(args, "bundle_id")
	if bundleID == "" {
		bundleID = playerBundleID
	}

	var from string
	if platform == "desktop" {
		from = filepath.Join(desktopParityDir(), parityFrameName(seq))
		data, err := os.ReadFile(from)
		if err != nil {
			return toolErr("pull_parity_frame: %v", err)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return toolErr("pull_parity_frame: %v", err)
		}
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			return toolErr("pull_parity_frame: %v", err)
		}
	} else {
		puller, ok := adapter.(device.AppFilePuller)
		if !ok {
			return toolErr("pull_parity_frame: %s devices cannot read an app container", platform)
		}
		from = parityContainerPath(platform, seq)
		if err := puller.PullAppFile(id, bundleID, from, dest); err != nil {
			return toolErr("pull_parity_frame: %s on %s: %v (was the player launched with parity_seq=%d, and has it drawn that frame?)",
				bundleID, dev, err, seq)
		}
	}
	fi, err := os.Stat(dest)
	if err != nil {
		return toolErr("pull_parity_frame: %v", err)
	}
	return toolJSON(pullParityFrameResult{
		Device: dev, Platform: platform, Seq: seq, From: from, Path: dest, Bytes: fi.Size(),
	})
}

// safeFileComponent turns a device id into one path component.
func safeFileComponent(s string) string {
	r := strings.NewReplacer("/", "_", ":", "_", "\\", "_", "..", "_")
	if out := r.Replace(s); out != "" {
		return out
	}
	return "device"
}
