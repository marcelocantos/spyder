// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/pigeon"
	"github.com/marcelocantos/pigeon/cwire"
	"github.com/marcelocantos/pigeon/pairing"
)

// 🎯T287: pairing confirmations, revokes and failures report what actually
// happened.

// startToCode begins a manual pairing and runs the player's side as far as
// the confirmation code, leaving the ceremony awaiting spyder's decision.
// The player's ceremony is returned so a test decides whether it answers,
// with the code the player shows, which accepting takes (🎯T286).
func (h *harness) startToCode(t *testing.T) (PairingInfo, *pairing.Ceremony, string) {
	t.Helper()
	// The player's ceremony lives as long as ctx, so ctx ends with the test.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	info, err := h.backend.BeginPairing(ctx, BeginPairingArgs{})
	if err != nil {
		t.Fatal(err)
	}
	pid := newPlayerIdentity(t)
	cer, err := pairing.Initiate(ctx, &pairing.InitiateArgs{Rendezvous: info.Token, Identity: pid, TLS: h.tls})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cer.Close() })
	code, err := cer.Code(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.backend.PairingStatus(ctx, info.ID, PairWaitingForPlayer, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	return info, cer, code
}

// decide gives the operator's verdict: the player's code to accept, or a
// reject.
func (h *harness) decide(id, code string, accept bool) (PairingInfo, error) {
	if accept {
		return h.backend.ConfirmPairing(id, code)
	}
	return h.backend.RejectPairing(id)
}

// After spyder rejects, the player is told, which can take several seconds
// when the player is slow to read. In that time the reject is final: status
// says rejected at once, and a contradicting accept is refused instead of
// being swallowed.
func TestRejectIsReportedAtOnceAndIsFinal(t *testing.T) {
	h := newHarness(t)
	info, _, code := h.startToCode(t) // the player never answers, so pigeon's Reject lingers

	if _, err := h.backend.RejectPairing(info.ID); err != nil {
		t.Fatal(err)
	}
	st, err := h.backend.PairingStatus(context.Background(), info.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != PairRejected {
		t.Fatalf("right after a reject, status is %q, not rejected", st.State)
	}

	// Let the ceremony goroutine take the decision off its channel; a
	// second decision must be refused even then.
	time.Sleep(300 * time.Millisecond)
	for _, accept := range []bool{true, false} {
		if _, err := h.decide(info.ID, code, accept); err == nil {
			t.Fatalf("a second decision (accept=%v) after a reject was accepted", accept)
		}
	}
	st, _ = h.backend.PairingStatus(context.Background(), info.ID, "", 0)
	if st.State != PairRejected || st.PeerID != "" {
		t.Fatalf("after the refused decisions: %+v", st)
	}
	if n := len(h.backend.Status().Bindings); n != 0 {
		t.Fatalf("%d bindings after a reject", n)
	}
}

// An accept is likewise final: a contradicting reject afterwards is refused
// and the pairing completes.
func TestAcceptIsFinal(t *testing.T) {
	h := newHarness(t)
	info, cer, code := h.startToCode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if _, err := h.backend.ConfirmPairing(info.ID, code); err != nil {
		t.Fatal(err)
	}
	if _, err := h.backend.RejectPairing(info.ID); err == nil {
		t.Fatal("a reject after an accept was taken")
	}
	if _, err := cer.Confirm(ctx); err != nil {
		t.Fatalf("player confirm: %v", err)
	}
	st, err := h.backend.PairingStatus(ctx, info.ID, PairConfirming, 10*time.Second)
	if err != nil || st.State != PairPaired {
		t.Fatalf("pairing ended %+v, %v", st, err)
	}
}

// A session whose binding lookup passed just before a revoke must still end:
// no session for a revoked player outlives the revoke.
func TestRevokeClosesASessionThatWasMidConnect(t *testing.T) {
	h := newHarness(t)
	p, st := h.pair(t, true)

	var revoked atomic.Bool
	h.backend.afterLookup = func(peer string) {
		// Pigeon looked the binding up and will accept the session; the
		// revoke lands before the session is tracked.
		if ok, err := h.backend.Revoke(peer); err != nil || !ok {
			t.Errorf("revoke: %v %v", ok, err)
		}
		revoked.Store(true)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, err := pigeon.Connect(ctx, &pigeon.ConnectArgs{Record: p.rec, Identity: p.id, TLS: h.tls})
	if err != nil {
		t.Logf("refused outright: %v", err)
		return
	}
	defer s.Close()
	waitFor(t, 5*time.Second, "lookup to run", revoked.Load)
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a session accepted around a revoke is still live")
	}
	waitFor(t, 5*time.Second, "tracking to clear", func() bool { return h.backend.Connected(st.PeerID) == 0 })
	if catalogOver(s, time.Second) {
		t.Fatal("a revoked player was served the catalogue")
	}
}

// Many callers cannot start more than MaxActiveCeremonies pairings; ended
// ceremonies do not count against the cap.
func TestConcurrentPairingsAreCapped(t *testing.T) {
	h := newHarness(t)
	const callers = MaxActiveCeremonies + 6
	var (
		wg       sync.WaitGroup
		started  atomic.Int32
		capped   atomic.Int32
		failures atomic.Int32
	)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_, err := h.backend.BeginPairing(ctx, BeginPairingArgs{})
			switch {
			case err == nil:
				started.Add(1)
			case errors.Is(err, ErrTooManyPairings):
				capped.Add(1)
			default:
				t.Errorf("BeginPairing: %v", err)
				failures.Add(1)
			}
		}()
	}
	wg.Wait()
	if started.Load() != MaxActiveCeremonies || capped.Load() != callers-MaxActiveCeremonies {
		t.Fatalf("%d callers: %d started, %d capped, %d failed; want %d started", callers, started.Load(), capped.Load(), failures.Load(), MaxActiveCeremonies)
	}

	// Ending one frees its slot.
	var open string
	h.backend.mu.Lock()
	for id := range h.backend.ceremonies {
		open = id
		break
	}
	h.backend.mu.Unlock()
	h.backend.mu.Lock()
	h.backend.ceremonies[open].setLocked(func(i *PairingInfo) { i.State = PairExpired })
	h.backend.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := h.backend.BeginPairing(ctx, BeginPairingArgs{}); err != nil {
		t.Fatalf("a slot freed by an ended pairing was not reusable: %v", err)
	}
	if _, err := h.backend.BeginPairing(ctx, BeginPairingArgs{}); !errors.Is(err, ErrTooManyPairings) {
		t.Fatalf("over the cap again: %v", err)
	}
}

// expires_at is the expiry the token carries (what the player checks), not
// a clock reading taken afterwards.
func TestPairingExpiresAtIsTheTokensExpiry(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	before := time.Now()
	info, err := h.backend.BeginPairing(ctx, BeginPairingArgs{})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := cwire.DecodePairingToken(info.Token)
	if err != nil {
		t.Fatal(err)
	}
	defer tok.Free()
	if !info.ExpiresAt.Equal(tok.Expiry()) {
		t.Fatalf("expires_at %v, but the token expires at %v", info.ExpiresAt, tok.Expiry())
	}
	if d := info.ExpiresAt.Sub(before); d < pairing.DefaultTokenTTL-2*time.Second || d > pairing.DefaultTokenTTL+time.Second {
		t.Fatalf("expires_at is %v after the call; want about %v", d, pairing.DefaultTokenTTL)
	}
}
