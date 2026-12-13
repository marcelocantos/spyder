// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"maps"
	"sync"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/goios"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

type lifecycleGate struct {
	permit     chan struct{}
	references int // holder + waiters; guarded by lifecycleMu
}

func lifecycleTool(name string) bool {
	switch name {
	case "install_app", "uninstall_app", "deploy_app", "launch_app", "terminate_app", "ensure_session", "launch_player", "app_spawn",
		"installed_version", "is_running", "list_apps", "device_state", "screenshot":
		return true
	default:
		return false
	}
}

// pinnedArg is the key under which withLifecycle hands a handler the
// device it resolved and locked. Its value is a *pinnedDevice, which no
// JSON or Starlark caller can supply, so only withLifecycle can pin.
const pinnedArg = "\x00pinned"

// pinnedDevice is a device reference resolved once: the adapter, the
// platform and the hardware id the gate was taken for.
type pinnedDevice struct {
	ref      string
	adapter  device.Adapter
	platform string
	id       string
}

// resolveArgs resolves the device a verb acts on. Inside withLifecycle
// it returns the resolution the gate was taken for, so a verb acts on
// the device it holds the gate of and nothing resolves the reference a
// second time; elsewhere it is resolveAdapter.
func (h *Handler) resolveArgs(args map[string]any, ref string) (device.Adapter, string, string, error) {
	if p, ok := args[pinnedArg].(*pinnedDevice); ok && p.ref == ref {
		return p.adapter, p.platform, p.id, nil
	}
	return h.resolveAdapter(ref)
}

// lockDevice takes the lifecycle gate of one device, by platform and
// hardware id, waiting for it until ctx ends. The caller releases it.
func (h *Handler) lockDevice(ctx context.Context, platform, id string) (release func(), err error) {
	key := platform + "\x00" + id
	h.lifecycleMu.Lock()
	if h.lifecycleGates == nil {
		h.lifecycleGates = make(map[string]*lifecycleGate)
	}
	gate := h.lifecycleGates[key]
	if gate == nil {
		gate = &lifecycleGate{permit: make(chan struct{}, 1)}
		gate.permit <- struct{}{}
		h.lifecycleGates[key] = gate
	}
	gate.references++
	h.lifecycleMu.Unlock()
	acquired := false
	var once sync.Once
	release = func() {
		once.Do(func() {
			if acquired {
				gate.permit <- struct{}{}
			}
			h.lifecycleMu.Lock()
			gate.references--
			if gate.references == 0 {
				delete(h.lifecycleGates, key)
			}
			h.lifecycleMu.Unlock()
		})
	}
	ended := goios.LifecyclePhase(ctx, "lifecycle.device_wait", "device_id", id)
	select {
	case <-ctx.Done():
		ended(ctx.Err())
		release()
		return nil, ctx.Err()
	case <-gate.permit:
		acquired = true
		ended(nil)
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// withLifecycle preserves complete same-device pipelines without holding the
// global handler state lock across provider work. It is shared by REST/MCP and
// Starlark. Status reads also wait, so their timeout cannot invalidate a
// legitimate install using the same provider channel. Cancellation while
// queued must never become a late device mutation.
//
// The reference is resolved once, before the wait, to know which gate to
// take. If the inventory changed during the wait so that the reference
// now means another device, the verb is refused: it would otherwise act
// on a device whose gate it does not hold. The handler is handed that
// one resolution (resolveArgs) instead of resolving again.
func (h *Handler) withLifecycle(ctx context.Context, name string, args map[string]any, fn toolFunc) (*mcpgo.CallToolResult, error) {
	ref, _ := args["device"].(string)
	// Normalise before reservation checks, including non-lifecycle verbs.
	// Registration still requires an explicit, stable inventory reference.
	if ref != "" && name != "pending_add" && name != "order_add" {
		serial, err := adbserver.EndpointID(ctx, h.inventory, ref)
		if err != nil {
			return toolErr("%v", err)
		}
		if serial != "" {
			args = maps.Clone(args)
			ref = serial
			args["device"] = ref
		}
	}
	if !lifecycleTool(name) || ref == "" {
		return fn(args)
	}
	h.mu.Lock()
	adapter, platform, id, err := h.resolveAdapter(ref)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	release, err := h.lockDevice(ctx, platform, id)
	if err != nil {
		return toolErr("lifecycle cancelled waiting for %s on %s: %v", name, ref, err)
	}
	defer release()
	h.mu.Lock()
	_, nowPlatform, nowID, err := h.resolveAdapter(ref)
	h.mu.Unlock()
	if err != nil || nowPlatform != platform || nowID != id {
		return toolErr("%s: %q meant %s device %s when this call began and no longer does (the inventory changed while it waited for the device); not touching either. Call again", name, ref, platform, id)
	}
	args[pinnedArg] = &pinnedDevice{ref: ref, adapter: adapter, platform: platform, id: id}
	defer delete(args, pinnedArg)
	return fn(args)
}
