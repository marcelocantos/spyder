// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Postures a foldable reports and the posture verb sets (🎯T296).
const (
	PostureFolded      = "folded"
	PostureHalfOpen    = "half_open"
	PostureUnfolded    = "unfolded"
	PostureRearDisplay = "rear_display"
)

// ErrPostureUnsupported is returned when a device cannot report or set a
// posture at all.
var ErrPostureUnsupported = errors.New("posture is not supported on this device")

// Display is one screen of a device. ID is what screenshot's display
// selector takes.
type Display struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	On     bool   `json:"on"`
}

// PostureStatus is a device's fold posture and its displays.
type PostureStatus struct {
	// Posture is folded, half_open, unfolded or rear_display; empty when
	// the device reports a state with no posture meaning.
	Posture string `json:"posture,omitempty"`
	// DeviceState is the platform's own name for the state (Android's
	// device_state service: CLOSED, HALF_OPENED, OPENED, ...).
	DeviceState string `json:"device_state,omitempty"`
	Foldable    bool   `json:"foldable"`
	// Width and Height are the active display's size in pixels.
	Width    int       `json:"width,omitempty"`
	Height   int       `json:"height,omitempty"`
	Displays []Display `json:"displays,omitempty"`
}

// PostureController is implemented by adapters that can report and set a
// foldable's posture.
type PostureController interface {
	Posture(ctx context.Context, id string) (PostureStatus, error)
	SetPosture(ctx context.Context, id, posture string) (PostureStatus, error)
}

// NormalizePosture maps the accepted spellings onto a posture constant.
func NormalizePosture(s string) (string, error) {
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "-", "_")) {
	case "folded", "fold", "closed":
		return PostureFolded, nil
	case "unfolded", "unfold", "open", "opened", "flat":
		return PostureUnfolded, nil
	case "half_open", "half_opened", "half_folded", "tabletop", "book":
		return PostureHalfOpen, nil
	}
	return "", fmt.Errorf("unknown posture %q; valid values: folded, unfolded, half_open", s)
}

// ScreenshotResult is a capture of one display.
type ScreenshotResult struct {
	PNG []byte
	// Display is the display captured, when the device has more than one
	// or the caller chose one.
	Display string
	// Displays lists the device's displays when it has more than one.
	Displays []Display
}

// displayScreenshotter is implemented by adapters whose devices can have
// more than one display.
type displayScreenshotter interface {
	ScreenshotDisplay(ctx context.Context, id, display string) (ScreenshotResult, error)
}

// ScreenshotDisplayContext captures one display. An empty display means
// the active one. Adapters that know only one display refuse a selector.
func ScreenshotDisplayContext(ctx context.Context, adapter Adapter, id, display string) (ScreenshotResult, error) {
	if a, ok := adapter.(displayScreenshotter); ok {
		if err := ctx.Err(); err != nil {
			return ScreenshotResult{}, err
		}
		return a.ScreenshotDisplay(ctx, id, display)
	}
	if display != "" {
		return ScreenshotResult{}, fmt.Errorf("display selection is supported on Android devices and iOS simulators only")
	}
	png, err := ScreenshotContext(ctx, adapter, id)
	return ScreenshotResult{PNG: png}, err
}

// pngSignature starts every PNG file.
var pngSignature = []byte("\x89PNG\r\n\x1a\n")
