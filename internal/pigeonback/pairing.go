// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/marcelocantos/pigeon/pairing"
	"github.com/marcelocantos/pigeon/qr"
)

// Pairing states, in order. paired, rejected, failed and expired are
// terminal.
const (
	PairWaitingForPlayer = "waiting_for_player" // token minted; no player yet
	PairCode             = "code"               // handshake done; awaiting the confirm decision
	PairConfirming       = "confirming"         // accepted here; awaiting the player's verdict
	PairPaired           = "paired"
	PairRejected         = "rejected"
	PairFailed           = "failed"
	PairExpired          = "expired"
)

// confirmGrace is how long after the token expires an in-flight ceremony
// may still wait for the confirm decision and the player's verdict.
const confirmGrace = 2 * time.Minute

// retainFinished is how long a finished ceremony stays queryable.
const retainFinished = 10 * time.Minute

// ErrDisabled is returned when no pigeon relay is configured.
var ErrDisabled = errors.New("pigeon is disabled (no relay configured; set SPYDER_PIGEON_RELAY or --pigeon-relay)")

// ErrUnknownPairing is returned for an unknown or forgotten pairing id.
var ErrUnknownPairing = errors.New("unknown pairing id")

// PairingInfo is a ceremony's externally visible state.
type PairingInfo struct {
	ID          string    `json:"pairing_id"`
	State       string    `json:"state"`
	Token       string    `json:"token,omitempty"`
	QR          string    `json:"qr,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
	AutoConfirm bool      `json:"auto_confirm"`
	Code        string    `json:"code,omitempty"`
	PeerID      string    `json:"peer_id,omitempty"`
	Error       string    `json:"error,omitempty"`
	InstanceID  string    `json:"instance_id"`
}

func terminal(state string) bool {
	switch state {
	case PairPaired, PairRejected, PairFailed, PairExpired:
		return true
	}
	return false
}

type ceremony struct {
	info     PairingInfo // guarded by Backend.mu
	changed  chan struct{}
	decision chan bool
	finished time.Time
}

// setState updates a ceremony and wakes status waiters. Callers hold b.mu.
func (c *ceremony) setLocked(mutate func(*PairingInfo)) {
	mutate(&c.info)
	close(c.changed)
	c.changed = make(chan struct{})
	if terminal(c.info.State) {
		c.finished = time.Now()
	}
}

// BeginPairingArgs configures one pairing.
type BeginPairingArgs struct {
	// AutoConfirm accepts the confirmation code without a human. Use it
	// only when spyder itself delivered the token to a device it controls
	// (e.g. over USB), so the device in hand is known.
	AutoConfirm bool
}

// pairDialAttempt bounds one relay registration for a pairing token. A QUIC
// dial to the relay occasionally stalls until its idle timeout (~30s) where
// a fresh dial succeeds at once, so BeginPairing retries short attempts.
var pairDialAttempt = 10 * time.Second

// BeginPairing mints a single-use pairing token and starts the ceremony in
// the background. The returned info carries the token and its QR code. ctx
// bounds only the relay registration; the ceremony runs on until the token
// expires.
func (b *Backend) BeginPairing(ctx context.Context, args BeginPairingArgs) (PairingInfo, error) {
	if !b.Enabled() {
		return PairingInfo{}, ErrDisabled
	}
	p, err := b.ensurePairer()
	if err != nil {
		return PairingInfo{}, err
	}
	var cer *pairing.Ceremony
	for {
		actx, stop := context.WithTimeout(ctx, pairDialAttempt)
		cer, err = p.Accept(actx)
		stop()
		if err == nil {
			break
		}
		if ctx.Err() != nil || b.ctx.Err() != nil {
			return PairingInfo{}, fmt.Errorf("pigeon pairing: %w", err)
		}
		slog.Warn("pigeon: pairing registration attempt failed; retrying", "error", err)
	}
	ttl := b.cfg.TokenTTL
	if ttl <= 0 {
		ttl = pairing.DefaultTokenTTL
	}
	var qrText bytes.Buffer
	qr.Print(&qrText, cer.Token)

	b.mu.Lock()
	b.gcCeremoniesLocked()
	b.cerSeq++
	id := fmt.Sprintf("p%d-%d", time.Now().Unix(), b.cerSeq)
	c := &ceremony{
		info: PairingInfo{
			ID: id, State: PairWaitingForPlayer, Token: cer.Token, QR: qrText.String(),
			ExpiresAt: time.Now().Add(ttl), AutoConfirm: args.AutoConfirm, InstanceID: b.instanceID,
		},
		changed:  make(chan struct{}),
		decision: make(chan bool, 1),
	}
	b.ceremonies[id] = c
	info := c.info
	b.mu.Unlock()

	slog.Info("pigeon: pairing started", "pairing_id", id, "auto_confirm", args.AutoConfirm, "expires_at", info.ExpiresAt)
	go b.runCeremony(c, cer)
	return info, nil
}

func (b *Backend) ensurePairer() (*pairing.Pairer, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pairer != nil {
		return b.pairer, nil
	}
	p, err := pairing.Register(b.ctx, &pairing.Args{
		Relay: b.cfg.RelayURL, Identity: b.identity, TLS: b.cfg.TLS, TokenTTL: b.cfg.TokenTTL,
	})
	if err != nil {
		return nil, fmt.Errorf("pigeon pairing: %w", err)
	}
	b.pairer = p
	return p, nil
}

func (b *Backend) runCeremony(c *ceremony, cer *pairing.Ceremony) {
	defer cer.Close()
	b.mu.Lock()
	deadline := c.info.ExpiresAt
	auto := c.info.AutoConfirm
	b.mu.Unlock()

	set := func(mutate func(*PairingInfo)) {
		b.mu.Lock()
		c.setLocked(mutate)
		b.mu.Unlock()
	}
	fail := func(state string, err error) {
		set(func(i *PairingInfo) {
			i.State = state
			i.Token, i.QR = "", ""
			if err != nil {
				i.Error = err.Error()
			}
		})
		slog.Info("pigeon: pairing ended", "pairing_id", c.info.ID, "state", state, "error", err)
	}

	codeCtx, stop := context.WithDeadline(b.ctx, deadline)
	code, err := cer.Code(codeCtx)
	stop()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			fail(PairExpired, nil)
		} else {
			fail(PairFailed, err)
		}
		return
	}
	set(func(i *PairingInfo) { i.State = PairCode; i.Code = code; i.Token, i.QR = "", "" })
	slog.Info("pigeon: pairing code ready", "pairing_id", c.info.ID, "code", code, "auto_confirm", auto)

	ctx, cancel := context.WithDeadline(b.ctx, deadline.Add(confirmGrace))
	defer cancel()
	accept := auto
	if !auto {
		select {
		case accept = <-c.decision:
		case <-ctx.Done():
			fail(PairExpired, nil)
			return
		}
	}
	if !accept {
		_ = cer.Reject(ctx)
		fail(PairRejected, errors.New("rejected on spyder"))
		return
	}
	set(func(i *PairingInfo) { i.State = PairConfirming })
	rec, err := cer.Confirm(ctx)
	if errors.Is(err, pairing.ErrRejected) {
		fail(PairRejected, errors.New("rejected on the player"))
		return
	}
	if err != nil {
		fail(PairFailed, err)
		return
	}
	if err := b.store.add(rec, time.Now()); err != nil {
		fail(PairFailed, fmt.Errorf("store binding: %w", err))
		return
	}
	set(func(i *PairingInfo) { i.State = PairPaired; i.PeerID = rec.PeerInstanceID })
	slog.Info("pigeon: player bound", "pairing_id", c.info.ID, "peer", rec.PeerInstanceID)
}

// PairingStatus returns a ceremony's state. If after is non-empty and equals
// the current state, it waits up to wait for a change first.
func (b *Backend) PairingStatus(ctx context.Context, id, after string, wait time.Duration) (PairingInfo, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		b.mu.Lock()
		c := b.ceremonies[id]
		if c == nil {
			b.mu.Unlock()
			return PairingInfo{}, ErrUnknownPairing
		}
		info, changed := c.info, c.changed
		b.mu.Unlock()
		if after == "" || info.State != after || terminal(info.State) || wait <= 0 {
			return info, nil
		}
		select {
		case <-changed:
			after = "" // report the new state
		case <-timer.C:
			return info, nil
		case <-ctx.Done():
			return info, nil
		}
	}
}

// ConfirmPairing records the operator's verdict on the code ("the code on
// the player matches"). Valid only in the code state of a ceremony that is
// not auto-confirming.
func (b *Backend) ConfirmPairing(id string, accept bool) (PairingInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.ceremonies[id]
	if c == nil {
		return PairingInfo{}, ErrUnknownPairing
	}
	if c.info.AutoConfirm {
		return c.info, errors.New("pairing auto-confirms; no decision needed")
	}
	if c.info.State != PairCode {
		return c.info, fmt.Errorf("pairing is %s, not awaiting a decision", c.info.State)
	}
	select {
	case c.decision <- accept:
	default:
		return c.info, errors.New("decision already given")
	}
	return c.info, nil
}

// gcCeremoniesLocked forgets ceremonies finished long ago.
func (b *Backend) gcCeremoniesLocked() {
	for id, c := range b.ceremonies {
		if !c.finished.IsZero() && time.Since(c.finished) > retainFinished {
			delete(b.ceremonies, id)
		}
	}
}
