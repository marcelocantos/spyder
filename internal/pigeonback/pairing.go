// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/marcelocantos/pigeon/cwire"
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

// pairingIDBytes is the randomness in a pairing id. The id is the handle
// for pair_status and pair_confirm, so it must not be guessable (🎯T286).
const pairingIDBytes = 16

// CodeAttemptsLeft ends ConfirmPairing's error for a wrong code that may
// be tried again; `spyder pair` asks for the code again only then.
const CodeAttemptsLeft = "attempt(s) left"

// maxCodeAttempts is how many wrong codes ConfirmPairing takes before it
// rejects the pairing, so the 6-digit code cannot be searched.
const maxCodeAttempts = 3

// MaxActiveCeremonies caps pairing ceremonies that have not ended. Each one
// holds a relay instance and a parked listen, and the verbs that start one
// are open to any local caller, so the count must not grow without bound.
const MaxActiveCeremonies = 8

// ErrTooManyPairings is returned by BeginPairing at MaxActiveCeremonies.
var ErrTooManyPairings = fmt.Errorf("too many pairings in progress (limit %d); finish or wait out the open ones", MaxActiveCeremonies)

// ErrDisabled is returned when no pigeon relay is configured.
var ErrDisabled = errors.New("pigeon is disabled (no relay configured; set SPYDER_PIGEON_RELAY or --pigeon-relay)")

// ErrUnknownPairing is returned for an unknown or forgotten pairing id.
var ErrUnknownPairing = errors.New("unknown pairing id")

// ErrWrongCode is returned when the code given to ConfirmPairing is not the
// one the player shows.
var ErrWrongCode = errors.New("the code does not match the player's")

// PairingInfo is a ceremony's externally visible state. Code is filled in
// only for an auto-confirming ceremony: for a manual one the operator must
// read the code off the player and give it to ConfirmPairing (🎯T286), so
// nothing that can reach the daemon may learn it from spyder.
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
	decided  bool   // a pair_confirm verdict was taken; guarded by Backend.mu
	code     string // the confirmation code, once the handshake is done; guarded by Backend.mu
	attempts int    // wrong codes given to ConfirmPairing; guarded by Backend.mu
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
	// Reserve a slot before the relay registration so concurrent callers
	// cannot all pass the check.
	b.mu.Lock()
	b.gcCeremoniesLocked()
	if b.activeCeremoniesLocked()+b.beginning >= MaxActiveCeremonies {
		b.mu.Unlock()
		return PairingInfo{}, ErrTooManyPairings
	}
	b.beginning++
	b.mu.Unlock()
	reserved := true
	release := func() {
		if reserved {
			reserved = false
			b.mu.Lock()
			b.beginning--
			b.mu.Unlock()
		}
	}
	defer release()

	p, err := b.ensurePairer()
	if err != nil {
		return PairingInfo{}, err
	}
	var cer *pairing.Ceremony
	// A relay that refuses the registration (a missing or wrong token)
	// answers at once, so retrying without a pause would hammer it; back
	// off as the backend's own registration does. An attempt that only ran
	// out of time says nothing about why the relay is not answering, so the
	// error returned when ctx ends is the last one that had a cause.
	backoff := registerBackoffMin
	var cause error
	for {
		actx, stop := context.WithTimeout(ctx, pairDialAttempt)
		cer, err = p.Accept(actx)
		timedOut := actx.Err() != nil
		stop()
		if err == nil {
			break
		}
		if !timedOut {
			cause = err
		}
		if ctx.Err() != nil || b.ctx.Err() != nil {
			if cause != nil {
				err = cause
			}
			return PairingInfo{}, fmt.Errorf("pigeon pairing: %w", err)
		}
		slog.Warn("pigeon: pairing registration attempt failed; retrying", "error", err, "retry_in", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
		case <-b.ctx.Done():
		}
		backoff = min(backoff*2, registerBackoffMax)
	}
	var idBytes [pairingIDBytes]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		_ = cer.Close()
		return PairingInfo{}, fmt.Errorf("pigeon pairing id: %w", err)
	}
	id := "p-" + hex.EncodeToString(idBytes[:])
	expires := tokenExpiry(cer.Token, b.cfg.TokenTTL)
	var qrText bytes.Buffer
	qr.Print(&qrText, cer.Token)

	b.mu.Lock()
	c := &ceremony{
		info: PairingInfo{
			ID: id, State: PairWaitingForPlayer, Token: cer.Token, QR: qrText.String(),
			ExpiresAt: expires, AutoConfirm: args.AutoConfirm, InstanceID: b.instanceID,
		},
		changed:  make(chan struct{}),
		decision: make(chan bool, 1),
	}
	b.ceremonies[id] = c
	b.beginning-- // the ceremony itself now counts
	reserved = false
	info := c.info
	b.mu.Unlock()

	slog.Info("pigeon: pairing started", "pairing_id", id, "auto_confirm", args.AutoConfirm, "expires_at", info.ExpiresAt)
	go b.runCeremony(c, cer)
	return info, nil
}

// tokenExpiry is the expiry the token carries (whole seconds, as encoded in
// the token), which is what the player checks. If the token cannot be
// decoded, it falls back to the configured lifetime from now.
func tokenExpiry(text string, ttl time.Duration) time.Time {
	if t, err := cwire.DecodePairingToken(text); err == nil {
		defer t.Free()
		if exp := t.Expiry(); !exp.IsZero() {
			return exp
		}
	} else {
		slog.Warn("pigeon: cannot read the pairing token's expiry; using the configured lifetime", "error", err)
	}
	if ttl <= 0 {
		ttl = pairing.DefaultTokenTTL
	}
	return time.Now().Add(ttl)
}

// activeCeremoniesLocked counts ceremonies that have not ended.
func (b *Backend) activeCeremoniesLocked() int {
	n := 0
	for _, c := range b.ceremonies {
		if !terminal(c.info.State) {
			n++
		}
	}
	return n
}

func (b *Backend) ensurePairer() (*pairing.Pairer, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pairer != nil {
		return b.pairer, nil
	}
	p, err := pairing.Register(b.ctx, &pairing.Args{
		Relay: b.cfg.RelayURL, Identity: b.identity, TLS: b.cfg.TLS, Token: b.cfg.Token, TokenTTL: b.cfg.TokenTTL,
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

	// A ceremony that has ended (ConfirmPairing records a rejection the
	// moment it is given) is never moved again.
	set := func(mutate func(*PairingInfo)) {
		b.mu.Lock()
		if !terminal(c.info.State) {
			c.setLocked(mutate)
		}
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
	set(func(i *PairingInfo) {
		c.code = code // set runs under b.mu
		i.State = PairCode
		i.Token, i.QR = "", ""
		if auto {
			i.Code = code
		}
	})
	// The code is not logged: for a manual pairing it is the operator's
	// proof that they hold the player.
	slog.Info("pigeon: pairing code ready", "pairing_id", c.info.ID, "auto_confirm", auto)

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
		// ConfirmPairing already reported the rejection; Reject only tells
		// the player and can linger for several seconds.
		fail(PairRejected, errors.New("rejected on spyder"))
		_ = cer.Reject(ctx)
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

// ConfirmPairing accepts a pairing when code is the 6-digit code the player
// shows, which the operator reads off the player (🎯T286). Valid only in the
// code state of a ceremony that is not auto-confirming. A wrong code returns
// ErrWrongCode; after maxCodeAttempts wrong codes the pairing is rejected.
func (b *Backend) ConfirmPairing(id, code string) (PairingInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, err := b.awaitingDecisionLocked(id)
	if err != nil {
		return c.info, err
	}
	code = normalizeCode(code)
	if code == "" {
		return c.info, errors.New("code is required: type the 6-digit code the player shows")
	}
	if subtle.ConstantTimeCompare([]byte(code), []byte(c.code)) != 1 {
		c.attempts++
		if left := maxCodeAttempts - c.attempts; left > 0 {
			return c.info, fmt.Errorf("%w (%d %s)", ErrWrongCode, left, CodeAttemptsLeft)
		}
		b.decideLocked(c, false)
		slog.Warn("pigeon: pairing rejected after wrong codes", "pairing_id", id, "attempts", c.attempts)
		return c.info, fmt.Errorf("%w; %d wrong codes, so the pairing is rejected", ErrWrongCode, c.attempts)
	}
	b.decideLocked(c, true)
	return c.info, nil
}

// RejectPairing refuses a pairing that awaits a decision (the operator does
// not recognise the player, or its code differs).
func (b *Backend) RejectPairing(id string) (PairingInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, err := b.awaitingDecisionLocked(id)
	if err != nil {
		return c.info, err
	}
	b.decideLocked(c, false)
	return c.info, nil
}

// awaitingDecisionLocked returns the ceremony for id if it waits for the
// operator's single decision. On error the returned ceremony is never nil,
// so callers can report its info.
func (b *Backend) awaitingDecisionLocked(id string) (*ceremony, error) {
	c := b.ceremonies[id]
	if c == nil {
		return &ceremony{}, ErrUnknownPairing
	}
	if c.info.AutoConfirm {
		return c, errors.New("pairing auto-confirms; no decision needed")
	}
	if c.info.State != PairCode {
		return c, fmt.Errorf("pairing is %s, not awaiting a decision", c.info.State)
	}
	if c.decided {
		return c, errors.New("decision already given")
	}
	return c, nil
}

// decideLocked takes the one decision a ceremony gets (awaitingDecisionLocked
// checked it is the first) and reports it at once; the ceremony goroutine
// acts on it.
func (b *Backend) decideLocked(c *ceremony, accept bool) {
	c.decided = true
	c.decision <- accept // buffered; only one decision is ever taken
	if accept {
		c.setLocked(func(i *PairingInfo) { i.State = PairConfirming })
	} else {
		c.setLocked(func(i *PairingInfo) {
			i.State = PairRejected
			i.Token, i.QR = "", ""
			i.Error = "rejected on spyder"
		})
	}
}

// normalizeCode drops the spaces and dashes a person may type inside a
// code ("123 456", "123-456").
func normalizeCode(code string) string {
	var out []byte
	for i := 0; i < len(code); i++ {
		switch ch := code[i]; ch {
		case ' ', '\t', '-':
		default:
			out = append(out, ch)
		}
	}
	return string(out)
}

// gcCeremoniesLocked forgets ceremonies finished long ago.
func (b *Backend) gcCeremoniesLocked() {
	for id, c := range b.ceremonies {
		if !c.finished.IsZero() && time.Since(c.finished) > retainFinished {
			delete(b.ceremonies, id)
		}
	}
}
