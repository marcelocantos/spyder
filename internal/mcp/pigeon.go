// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/pigeonback"
)

// Pigeon player binding (🎯T93.2): a player binds once to this daemon over
// pigeon and can then play any stream server registered with it.

// maxPairStatusWait caps pair_status's long poll (under the fast-read
// dispatch deadline).
const maxPairStatusWait = 10 * time.Second

// errAutoConfirmUntrusted is pair_player's refusal of auto_confirm from a
// caller that did not show the local-auth credential (🎯T286).
var errAutoConfirmUntrusted = errors.New("auto_confirm refused: only a trusted local caller may bind a player without a human. " +
	"Run `spyder pair --auto-confirm` as the user who runs the daemon (it sends the credential in ~/.spyder/local-auth), " +
	"or pair without auto_confirm and confirm with pair_confirm and the code the player shows")

// SetPigeon installs the daemon's pigeon backend.
func (h *Handler) SetPigeon(b *pigeonback.Backend) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.pigeon = b
	h.mu.Unlock()
}

// SetPigeonUnavailable records why the daemon has no pigeon backend although
// one was wanted (its state could not be loaded), so the pigeon verbs say so
// instead of claiming pigeon is disabled by configuration (🎯T287).
func (h *Handler) SetPigeonUnavailable(err error) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.pigeonErr = err
	h.mu.Unlock()
}

// pigeonUnavailable is the reason the backend failed to start, or nil.
func (h *Handler) pigeonUnavailable() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pigeonErr
}

// Pigeon returns the daemon's pigeon backend, or nil.
func (h *Handler) Pigeon() *pigeonback.Backend {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pigeon
}

func (h *Handler) pigeonOrErr() (*pigeonback.Backend, error) {
	b := h.Pigeon()
	if b == nil {
		if err := h.pigeonUnavailable(); err != nil {
			return nil, err
		}
		return nil, pigeonback.ErrDisabled
	}
	return b, nil
}

func pigeonDefinitions() []mcpgo.Tool {
	return []mcpgo.Tool{
		mcpgo.NewTool("pair_player",
			mcpgo.WithDescription("Bind a stream player to this spyder over pigeon (🎯T93.2). Mints a single-use pairing token (valid 5 minutes) and starts the pigeon pairing ceremony. Returns {pairing_id, token, qr, expires_at, instance_id, state}. Show `qr` (terminal QR of the token) or hand `token` to the player; then poll pair_status. Once the player's handshake completes, pair_status reports state=code. For a manual pairing spyder does not reveal the code: the operator reads the 6-digit code off the player and passes it to pair_confirm. auto_confirm=true accepts the code without a human — only for a token spyder itself delivered to a device it controls (e.g. over USB), and only from a trusted local caller (`spyder pair --auto-confirm`, which shows the credential in ~/.spyder/local-auth); other callers are refused. A bound player can play every server in the stream catalogue; it reconnects without re-pairing across restarts."),
			mcpgo.WithBoolean("auto_confirm", mcpgo.Description("Accept the confirmation code without a human (automation; the token must reach the device through a channel spyder controls). Trusted local callers only.")),
		),
		mcpgo.NewTool("pair_status",
			mcpgo.WithDescription("State of a pairing started by pair_player: waiting_for_player → code (awaiting pair_confirm; carries `code` only for an auto_confirm pairing) → confirming → paired (carries `peer_id`), or rejected / failed / expired. With `after` set to the last state seen, waits up to wait_ms (max 10000) for it to change."),
			mcpgo.WithString("pairing_id", mcpgo.Required(), mcpgo.Description("pairing_id from pair_player")),
			mcpgo.WithString("after", mcpgo.Description("Last state seen; return as soon as the state differs")),
			mcpgo.WithNumber("wait_ms", mcpgo.Description("Long-poll budget when `after` is set (default 0, max 10000)")),
		),
		mcpgo.NewTool("pair_confirm",
			mcpgo.WithDescription("Decide a pairing that awaits confirmation (state=code). To accept, pass the 6-digit `code` the player shows (the operator reads it off the player; spyder never reveals it). A wrong code is refused; after 3 wrong codes the pairing is rejected. accept=false rejects without a code. Nothing is stored unless both sides accept."),
			mcpgo.WithString("pairing_id", mcpgo.Required(), mcpgo.Description("pairing_id from pair_player")),
			mcpgo.WithString("code", mcpgo.Description("The 6-digit code shown on the player (required unless accept=false)")),
			mcpgo.WithBoolean("accept", mcpgo.Description("false rejects the pairing; default true")),
		),
		mcpgo.NewTool("pairings",
			mcpgo.WithDescription("Pigeon backend status and the players bound to this spyder: {enabled, relay, instance_id, registered, token_configured, last_error, lan_addr, bindings:[{peer_id, paired_at, connected}]}."),
		),
		mcpgo.NewTool("pairing_revoke",
			mcpgo.WithDescription("Unbind a player (by peer_id from pairings) and end its live sessions. It must pair again to reconnect."),
			mcpgo.WithString("peer_id", mcpgo.Required(), mcpgo.Description("Player instance id")),
		),
	}
}

func (h *Handler) handlePairPlayer(args map[string]any) (*mcpgo.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DeadlineFastRead)
	defer cancel()
	return h.handlePairPlayerContext(ctx, args)
}

// handlePairPlayerContext registers a pairing instance at the relay; the
// dial is bounded by ctx (the dispatch deadline), so a stalled relay ends
// the call instead of wedging the daemon.
func (h *Handler) handlePairPlayerContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	auto := optBoolArg(args, "auto_confirm", false)
	if auto && !localauth.Trusted(ctx) {
		return toolErr("%v", errAutoConfirmUntrusted)
	}
	b, err := h.pigeonOrErr()
	if err != nil {
		return toolErr("%v", err)
	}
	info, err := b.BeginPairing(ctx, pigeonback.BeginPairingArgs{AutoConfirm: auto})
	if err != nil {
		return toolErr("%v", err)
	}
	return toolJSON(info)
}

func (h *Handler) handlePairStatus(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handlePairStatusContext(context.Background(), args)
}

func (h *Handler) handlePairStatusContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	b, err := h.pigeonOrErr()
	if err != nil {
		return toolErr("%v", err)
	}
	id, err := requireString(args, "pairing_id")
	if err != nil {
		return toolErr("%v", err)
	}
	wait := min(time.Duration(optFloat(args, "wait_ms"))*time.Millisecond, maxPairStatusWait)
	info, err := b.PairingStatus(ctx, id, optString(args, "after"), wait)
	if err != nil {
		return toolErr("%v", err)
	}
	info.Token, info.QR = "", "" // pair_player already returned them
	return toolJSON(info)
}

func (h *Handler) handlePairConfirm(args map[string]any) (*mcpgo.CallToolResult, error) {
	b, err := h.pigeonOrErr()
	if err != nil {
		return toolErr("%v", err)
	}
	id, err := requireString(args, "pairing_id")
	if err != nil {
		return toolErr("%v", err)
	}
	var info pigeonback.PairingInfo
	if optBoolArg(args, "accept", true) {
		info, err = b.ConfirmPairing(id, pairCodeArg(args))
	} else {
		info, err = b.RejectPairing(id)
	}
	if err != nil {
		return toolErr("%v", err)
	}
	info.Token, info.QR = "", ""
	return toolJSON(info)
}

// pairCodeArg reads pair_confirm's code. A JSON or Starlark number is
// accepted too; it has lost any leading zeros, which are put back.
func pairCodeArg(args map[string]any) string {
	switch v := args["code"].(type) {
	case string:
		return v
	case float64:
		if v >= 0 && v < pairCodeLimit && v == float64(int64(v)) {
			return fmt.Sprintf("%06d", int64(v))
		}
	case int64:
		if v >= 0 && v < pairCodeLimit {
			return fmt.Sprintf("%06d", v)
		}
	case int:
		if v >= 0 && v < pairCodeLimit {
			return fmt.Sprintf("%06d", v)
		}
	}
	return ""
}

// pairCodeLimit bounds a numeric code: pigeon's codes have six digits.
const pairCodeLimit = 1_000_000

type pairingsBinding struct {
	pigeonback.BindingInfo
	Connected int `json:"connected"`
}

func (h *Handler) handlePairings(map[string]any) (*mcpgo.CallToolResult, error) {
	b := h.Pigeon()
	if b == nil {
		out := map[string]any{"enabled": false, "bindings": []any{}}
		if err := h.pigeonUnavailable(); err != nil {
			out["error"] = err.Error()
		}
		return toolJSON(out)
	}
	st := b.Status()
	out := struct {
		pigeonback.Status
		Bindings []pairingsBinding `json:"bindings"`
	}{Status: st, Bindings: []pairingsBinding{}}
	for _, bi := range st.Bindings {
		out.Bindings = append(out.Bindings, pairingsBinding{BindingInfo: bi, Connected: b.Connected(bi.PeerID)})
	}
	return toolJSON(out)
}

func (h *Handler) handlePairingRevoke(args map[string]any) (*mcpgo.CallToolResult, error) {
	b, err := h.pigeonOrErr()
	if err != nil {
		return toolErr("%v", err)
	}
	peer, err := requireString(args, "peer_id")
	if err != nil {
		return toolErr("%v", err)
	}
	ok, err := b.Revoke(peer)
	if err != nil {
		return toolErr("revoke %s: %v", peer, err)
	}
	if !ok {
		return toolErr("%v", errors.New("no such binding: "+peer))
	}
	return toolJSON(map[string]any{"revoked": peer})
}
