// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/device"
)

// handlePosture reports a device's fold posture or, given state, folds,
// unfolds or half-opens a foldable emulator and waits for its displays to
// settle (🎯T296). Reading is open to anyone; changing it is gated on the
// device's reservation, like rotate.
func (h *Handler) handlePosture(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handlePostureContext(context.Background(), args)
}

func (h *Handler) handlePostureContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	state := optString(args, "state")
	owner := optString(args, "owner")
	if state != "" {
		if _, err := device.NormalizePosture(state); err != nil {
			return toolErr("%v", err)
		}
	}

	h.mu.Lock()
	if state != "" {
		if res := h.authorize(dev, owner); res != nil {
			h.mu.Unlock()
			return res, nil
		}
	}
	adapter, _, id, err := h.resolveAdapter(dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	pc, ok := adapter.(device.PostureController)
	if !ok {
		return toolErr("posture on %s: %v (Android devices and emulators report it; foldable emulators can be folded)", dev, device.ErrPostureUnsupported)
	}
	if state == "" {
		st, err := pc.Posture(ctx, id)
		if err != nil {
			return toolErr("posture on %s: %v", dev, err)
		}
		return toolJSON(postureResult{Device: dev, PostureStatus: st})
	}
	st, err := pc.SetPosture(ctx, id, state)
	if err != nil {
		return toolErr("posture %s on %s: %v", state, dev, err)
	}
	return toolJSON(postureResult{Device: dev, PostureStatus: st})
}

type postureResult struct {
	Device string `json:"device"`
	device.PostureStatus
}
