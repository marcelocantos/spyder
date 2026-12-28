// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"log/slog"
	"os"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/reservations"
)

// AttachIOSAgent binds the shipped XCTest supervisor to the handler's
// iOS adapter. A stub adapter (unit tests, daemon.Build without the
// serve opt-in) is left alone so nothing launches a runner. iosBin is
// the daemon's go-ios; the DeviceKit backend (🎯T175) launches its
// runner with it.
func (h *Handler) AttachIOSAgent(resv *reservations.Store, iosBin string) {
	ios, ok := h.ios.(*device.IOSAdapter)
	if !ok || ios == nil {
		return
	}
	host := device.NewAutomationHost(ios)
	host.DeviceKit = device.DeviceKitAgentFromEnv(iosBin)
	if err := host.DeviceKit.Err(); err != nil {
		slog.Error("resident agent backend misconfigured; supervision fails closed", "error", err)
	} else if host.DeviceKit != nil {
		slog.Info("resident agent backend", "backend", "devicekit", "devices", os.Getenv(device.EnvIOSAgentDevices), "ios", iosBin)
	}
	effects := host.Effects()
	effects.StopAUT = h.stopIdleApp
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		RunnerBundleFor: host.RunnerBundleFor,
		Effects:         effects,
		Probe:           host.Probe,
		OnSnapshot:      func(snap agent.Snapshot) { h.noteAgent(snap) },
		OwnerOf: func(id string) (string, bool) {
			if resv == nil {
				return "", false
			}
			r, ok := resv.Get(id)
			if !ok || r.Owner == "" {
				return "", false
			}
			return r.Owner, true
		},
	})
	ios.BindSupervisor(sup)
	ios.SetAgentKick(h.KickAgents)
	h.bindAgentHealth(sup, host)
}

func (h *Handler) noteLaunchedAUT(id, bundle string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	host := h.agentHost
	h.mu.Unlock()
	if host != nil {
		host.NoteLaunched(id, bundle)
	}
}

// AgentSupervisor is the shipped per-device supervisor, or nil when
// this process did not opt into XCTest supervision.
func (h *Handler) AgentSupervisor() *agent.Supervisor {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.agents
}

// TickAgents is one supervision pass over currently listed iOS devices.
// It is not called from unit-test daemons.
func (h *Handler) TickAgents() {
	if h == nil {
		return
	}
	h.mu.Lock()
	sup := h.agents
	ios := h.ios
	h.mu.Unlock()
	if sup == nil || ios == nil {
		return
	}
	list, err := ios.List()
	if err != nil {
		slog.Warn("agent tick list", "error", err)
		return
	}
	for _, info := range list {
		if info.Platform != "" && info.Platform != "ios" {
			continue
		}
		if info.UUID == "" {
			continue
		}
		id := info.UUID
		if h.personalDevice(id) || !h.tryAgent(id) {
			continue
		}
		// One pass per device. A slow launch must not delay the rest,
		// and this call does not wait for it.
		go func() {
			defer h.doneAgent(id)
			if _, err := sup.Tick(id); err != nil {
				slog.Warn("agent tick", "device", id, "error", err)
			}
		}()
	}
}

// KickAgents asks the supervision loop for a pass now (after a USB
// attach). It never blocks; kicks while one is pending coalesce.
func (h *Handler) KickAgents() {
	if h == nil {
		return
	}
	select {
	case h.agentKick <- struct{}{}:
	default:
	}
}

// AgentKicks is the channel the daemon's supervision loop selects on.
func (h *Handler) AgentKicks() <-chan struct{} { return h.agentKick }

// StopAgents ends resident XCTest sessions. Idle does not. It reports
// whether any DeviceKit runner was left running for the next daemon.
func (h *Handler) StopAgents() (leftRunners bool) {
	if h == nil {
		return false
	}
	h.mu.Lock()
	h.agentStop = true
	host := h.agentHost
	h.mu.Unlock()
	if host != nil {
		return host.Shutdown() > 0
	}
	return false
}

// gateAgent rejects a mutation when a supervised client already owns
// the device and the caller is not that owner. Before any client has
// called agent_ensure, the existing reservation check stands.
func (h *Handler) gateAgent(deviceID, owner string, kind agent.Mutation) *mcpgo.CallToolResult {
	sup := h.agents
	if sup == nil || deviceID == "" || !sup.HasOwner(deviceID) {
		return nil
	}
	if err := sup.Mutate(deviceID, owner, kind); err != nil {
		res, _ := toolErr("%v", err)
		return res
	}
	return nil
}

func (h *Handler) gateAgentAny(owner string, kind agent.Mutation, ids ...string) *mcpgo.CallToolResult {
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if res := h.gateAgent(id, owner, kind); res != nil {
			return res
		}
	}
	return nil
}

// agentDeviceKey resolves an alias or UDID to the supervisor's key. A
// name that matches no device is an error: answering for it as if it
// were a device still starting up misreports a typo as a stuck agent.
func (h *Handler) agentDeviceKey(dev string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, _, id, err := h.resolveAdapter(dev)
	if err != nil {
		return "", err
	}
	if id == "" {
		return dev, nil
	}
	return id, nil
}

func (h *Handler) handleAgentEnsure(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner, err := requireString(args, "owner")
	if err != nil {
		return nil, err
	}
	if h.agents == nil {
		return toolErr("agent supervision is not enabled")
	}
	ensure := h.agents.Ensure
	if retry, _ := args["retry"].(bool); retry {
		ensure = h.agents.Retry
	}
	key, err := h.agentDeviceKey(dev)
	if err != nil {
		return toolErr("agent_ensure on %s: %v", dev, err)
	}
	snap, err := ensure(key, owner)
	if err != nil {
		return toolErr("agent_ensure on %s: %v", dev, err)
	}
	return toolJSON(h.presentAgent(snap))
}

func (h *Handler) handleAgentRetry(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	if h.agents == nil {
		return toolErr("agent supervision is not enabled")
	}
	key, err := h.agentDeviceKey(dev)
	if err != nil {
		return toolErr("agent_retry on %s: %v", dev, err)
	}
	snap, err := h.agents.Attend(key)
	if err != nil {
		return toolErr("agent_retry on %s: %v", dev, err)
	}
	return toolJSON(h.presentAgent(snap))
}

func (h *Handler) handleAgentIdle(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner, err := requireString(args, "owner")
	if err != nil {
		return nil, err
	}
	if h.agents == nil {
		return toolErr("agent supervision is not enabled")
	}
	key, err := h.agentDeviceKey(dev)
	if err != nil {
		return toolErr("agent_idle on %s: %v", dev, err)
	}
	snap, err := h.agents.Idle(key, owner)
	if err != nil {
		return toolErr("agent_idle on %s: %v", dev, err)
	}
	return toolJSON(h.presentAgent(snap))
}

func (h *Handler) handleAgentStatus(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	if h.agents == nil {
		return toolErr("agent supervision is not enabled")
	}
	key, err := h.agentDeviceKey(dev)
	if err != nil {
		if snap, ok := h.agents.Snapshot(dev); ok {
			return toolJSON(h.presentAgent(snap))
		}
		return toolErr("agent_status on %s: %v", dev, err)
	}
	snap, ok := h.agents.Snapshot(key)
	if !ok {
		snap, ok = h.agents.Snapshot(dev)
	}
	if !ok {
		return toolJSON(agent.Snapshot{DeviceID: key, Condition: agent.CondStartup})
	}
	return toolJSON(h.presentAgent(snap))
}

func agentDefinitions() []mcpgo.Tool {
	return []mcpgo.Tool{
		mcpgo.NewTool("agent_ensure",
			mcpgo.WithDescription("Admit the reservation owner onto the daemon's resident XCTest automation agent for one tethered iOS device (🎯T163, 🎯T175). The agent is AlertRunner, or DeviceKit (JSON-RPC on device port 12004) for devices the daemon is configured to run it on. Spyder reuses a healthy runner and can adopt an answering DeviceKit host left by its previous daemon. It leaves foreign hosts alone. Consent required, lock, disconnect, and a dead runner past the retry cap are not reported ready. retry=true starts a fresh attempt budget after RetryExhausted or a consent prompt; use it when someone is at the device to approve. A live launch waiting for approval reports consent_pending and becomes ready on that same launch once approved; it is not relaunched while it waits."),
			mcpgo.WithString("device", mcpgo.Required(), mcpgo.Description("Device alias or UDID")),
			mcpgo.WithString("owner", mcpgo.Required(), mcpgo.Description("Reservation owner")),
			mcpgo.WithBoolean("retry", mcpgo.Description("Clear the attempt cap and the recorded consent failure before ensuring. Reservation holder only. The attended command when the device is free is agent_retry.")),
		),
		mcpgo.NewTool("agent_retry",
			mcpgo.WithDescription("Start one attended automation retry for an iOS device (🎯T339). Refused while the device is reserved. Call it while holding the unlocked device, when nobody else holds it: the approval prompt is sent by this call, and it lasts about 60 seconds. Spyder does not send another prompt on a timer."),
			mcpgo.WithString("device", mcpgo.Required(), mcpgo.Description("Device alias or UDID")),
		),
		mcpgo.NewTool("agent_idle",
			mcpgo.WithDescription("Stop the app under test and drop the build/Unity lease and any host xcodebuild or client testmanagerd session (🎯T163). The app is stopped once, and only if spyder launched it under your lease and nobody is using the device; otherwise aut_note says why it was left running (terminate_app is the explicit stop). A healthy runner stays up: idle never ends the resident agent. Requires the per-device owner."),
			mcpgo.WithString("device", mcpgo.Required(), mcpgo.Description("Device alias or UDID")),
			mcpgo.WithString("owner", mcpgo.Required(), mcpgo.Description("Reservation owner")),
		),
		mcpgo.NewTool("agent_status",
			mcpgo.WithDescription("Read the bounded XCTest agent condition for one device (🎯T163). Read-only. Ready is false while consent is required or the runner has failed. After an approval attempt ends, recovery explains how to request another."),
			mcpgo.WithString("device", mcpgo.Required(), mcpgo.Description("Device alias or UDID")),
		),
	}
}
