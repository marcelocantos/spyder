// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/pigeon"
	"github.com/marcelocantos/pigeon/crypto"
	"github.com/marcelocantos/pigeon/pairing"
)

// Bad pairing inputs (🎯T266): a pairing token offered a second time, and
// one player's record offered by another identity.

// reuseBudget bounds one attempt to pair with a spent token. A refusal is
// quick; a handshake nobody answers ends at pigeon's own 10 s deadline.
const reuseBudget = 15 * time.Second

func newPlayerIdentity(t *testing.T) crypto.Identity {
	t.Helper()
	return identityAt(t, t.TempDir()+"/player.json")
}

// tryPair runs the player side of a ceremony with token as far as it will
// go. It reports whether the player obtained a confirmation code, which
// only a completed handshake produces.
func (h *harness) tryPair(t *testing.T, token string, id crypto.Identity) (code string, ok bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), reuseBudget)
	defer cancel()
	cer, err := pairing.Initiate(ctx, &pairing.InitiateArgs{Rendezvous: token, Identity: id, TLS: h.tls})
	if err != nil {
		t.Logf("spent token refused at dial: %v", err)
		return "", false
	}
	defer cer.Close()
	code, err = cer.Code(ctx)
	if err != nil {
		t.Logf("spent token refused at handshake: %v", err)
		return "", false
	}
	return code, true
}

// boundOnDisk returns the player ids in bindings.json.
func (h *harness) boundOnDisk(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(BindingsPath(h.stateDir))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var sf storeFile
	if err := json.Unmarshal(data, &sf); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for id := range sf.Bindings {
		ids = append(ids, id)
	}
	return ids
}

// requireOnlyBound checks memory, disk and the lookup pigeon calls: exactly
// the players in want are bound, and stranger is not.
func (h *harness) requireOnlyBound(t *testing.T, stranger crypto.Identity, want ...string) {
	t.Helper()
	got := h.backend.Status().Bindings
	disk := h.boundOnDisk(t)
	if len(got) != len(want) || len(disk) != len(want) {
		t.Fatalf("bound players: memory %+v, disk %v, want %v", got, disk, want)
	}
	for i, id := range want {
		if got[i].PeerID != id {
			t.Fatalf("bound players: memory %+v, want %v", got, want)
		}
	}
	strangerID := crypto.InstanceIDFromPublicKey(stranger.PublicKey())
	if rec, err := h.backend.lookup(strangerID); err == nil {
		t.Fatalf("lookup gave an unbound player a record for %s", rec.PeerInstanceID)
	}
}

func TestSpentPairingTokenPairsNobodyElse(t *testing.T) {
	h := newHarness(t)
	first, st := h.pair(t, false)
	token := h.token

	second := newPlayerIdentity(t)
	if code, ok := h.tryPair(t, token, second); ok {
		t.Fatalf("a token that already paired gave a second player the confirmation code %s", code)
	}
	h.requireOnlyBound(t, second, st.PeerID)

	// The player the token did pair is unaffected.
	s := h.connect(t, first)
	waitFor(t, 5*time.Second, "first player connected", func() bool { return h.backend.Connected(st.PeerID) == 1 })
	_ = s.Close()
}

// While the operator is still deciding on a code, the token is already
// spent: a second player offering it gets no code, and the decision that
// follows still binds only the first.
func TestPairingTokenIsSpentOnceAPlayerHasACode(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	info, err := h.backend.BeginPairing(ctx, BeginPairingArgs{})
	if err != nil {
		t.Fatal(err)
	}
	firstID := newPlayerIdentity(t)
	cer, err := pairing.Initiate(ctx, &pairing.InitiateArgs{Rendezvous: info.Token, Identity: firstID, TLS: h.tls})
	if err != nil {
		t.Fatal(err)
	}
	defer cer.Close()
	firstCode, err := cer.Code(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st, err := h.backend.PairingStatus(ctx, info.ID, PairWaitingForPlayer, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != PairCode || st.Code != "" {
		t.Fatalf("status %+v, first player's code %s", st, firstCode)
	}
	// Once a player holds a code the token is of no further use, so the
	// backend stops holding it.
	if st.Token != "" || st.QR != "" {
		t.Fatalf("backend still holds the token after the handshake: %+v", st)
	}

	second := newPlayerIdentity(t)
	if code, ok := h.tryPair(t, info.Token, second); ok {
		t.Fatalf("a second player got the code %s from a token whose ceremony is awaiting a decision", code)
	}
	h.requireOnlyBound(t, second)

	if _, err := h.backend.ConfirmPairing(info.ID, firstCode); err != nil {
		t.Fatal(err)
	}
	if _, err := cer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	firstPeer := crypto.InstanceIDFromPublicKey(firstID.PublicKey())
	waitFor(t, 10*time.Second, "first player bound", func() bool { return h.backend.store.has(firstPeer) })
	h.requireOnlyBound(t, second, firstPeer)
}

func TestRejectedPairingTokenCannotBeOfferedAgain(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	info, err := h.backend.BeginPairing(ctx, BeginPairingArgs{})
	if err != nil {
		t.Fatal(err)
	}
	rejected := newPlayerIdentity(t)
	cer, err := pairing.Initiate(ctx, &pairing.InitiateArgs{Rendezvous: info.Token, Identity: rejected, TLS: h.tls})
	if err != nil {
		t.Fatal(err)
	}
	defer cer.Close()
	code, err := cer.Code(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.backend.PairingStatus(ctx, info.ID, PairWaitingForPlayer, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := h.backend.RejectPairing(info.ID); err != nil {
		t.Fatal(err)
	}
	// The player reads the verdict; until it does (or 10 s pass) the
	// backend keeps the ceremony open to deliver it.
	if _, err := cer.Confirm(ctx); !errors.Is(err, pairing.ErrRejected) {
		t.Fatalf("player confirm after the operator's no: %v", err)
	}
	if st, _ := h.backend.PairingStatus(ctx, info.ID, PairCode, 10*time.Second); st.State != PairRejected {
		t.Fatalf("after the operator's no: %+v", st)
	}

	// The same player, and another, try the rejected token again.
	for _, id := range []crypto.Identity{rejected, newPlayerIdentity(t)} {
		if code, ok := h.tryPair(t, info.Token, id); ok {
			t.Fatalf("a rejected token gave out the code %s", code)
		}
		h.requireOnlyBound(t, id)
	}
	// A decision arriving now changes nothing.
	if _, err := h.backend.ConfirmPairing(info.ID, code); err == nil {
		t.Fatal("a rejected pairing accepted a second decision")
	}
	h.requireOnlyBound(t, rejected)
}

// catalogOver reports whether a session reaches the backend's catalogue,
// the first thing a bound player is given.
func catalogOver(s *pigeon.Session, budget time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	st, err := s.OpenStream(ctx, CatalogStream)
	if err != nil {
		return false
	}
	_, err = st.Recv(ctx)
	return err == nil
}

// A player's record holds the pairing secret but not the player's private
// key. Someone who copies the record must not be able to use it under a
// key of their own: not as copied, and not rewritten to name that key.
func TestAnotherIdentityCannotUseAPlayersRecord(t *testing.T) {
	h := newHarness(t)
	owner, st := h.pair(t, true)
	thief := newPlayerIdentity(t)
	thiefPeer := crypto.InstanceIDFromPublicKey(thief.PublicKey())

	forged := *owner.rec
	forged.LocalStaticPublic = thief.PublicKey()

	for name, rec := range map[string]*crypto.PairingRecord{"the record as copied": owner.rec, "the record rewritten for the thief's key": &forged} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s, err := pigeon.Connect(ctx, &pigeon.ConnectArgs{Record: rec, Identity: thief, TLS: h.tls})
		cancel()
		if err != nil {
			t.Logf("%s: refused: %v", name, err)
			continue
		}
		// The client may see its side of the handshake finish before the
		// backend refuses; what matters is that it is given nothing.
		if catalogOver(s, 3*time.Second) {
			t.Fatalf("%s: another identity was served the catalogue", name)
		}
		_ = s.Close()
	}
	if n := h.backend.Connected(thiefPeer) + h.backend.Connected(st.PeerID); n != 0 {
		t.Fatalf("%d sessions tracked after only the thief dialled", n)
	}
	h.requireOnlyBound(t, thief, st.PeerID)

	// The lookup pigeon calls hands the owner's record to the owner only.
	rec, err := h.backend.lookup(st.PeerID)
	if err != nil || rec.PeerInstanceID != st.PeerID {
		t.Fatalf("owner lookup: %v %v", rec, err)
	}

	// Control: the same record under the owner's key is served.
	s := h.connect(t, owner)
	if !catalogOver(s, 5*time.Second) {
		t.Fatal("the record's owner was not served the catalogue")
	}
}

// startManual begins a manual pairing and runs a fresh player up to its
// code (🎯T286 helpers).
func (h *harness) startManual(t *testing.T, ctx context.Context) (PairingInfo, *pairing.Ceremony, crypto.Identity, string) {
	t.Helper()
	info, err := h.backend.BeginPairing(ctx, BeginPairingArgs{})
	if err != nil {
		t.Fatal(err)
	}
	id := newPlayerIdentity(t)
	cer, err := pairing.Initiate(ctx, &pairing.InitiateArgs{Rendezvous: info.Token, Identity: id, TLS: h.tls})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cer.Close() })
	code, err := cer.Code(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st, err := h.backend.PairingStatus(ctx, info.ID, PairWaitingForPlayer, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != PairCode {
		t.Fatalf("status after the handshake: %+v", st)
	}
	if st.Code != "" {
		t.Fatalf("status reveals a manual pairing's code %q; only the player may show it", st.Code)
	}
	return info, cer, id, code
}

// wrongCode returns a well-formed code that is not code.
func wrongCode(code string) string {
	if code == "000000" {
		return "000001"
	}
	return "000000"
}

// A pairing id is the only handle on a ceremony, so it must not be
// guessable from another one (🎯T286).
func TestPairingIDsAreUnguessable(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	seen := map[string]bool{}
	for range 3 {
		info, err := h.backend.BeginPairing(ctx, BeginPairingArgs{})
		if err != nil {
			t.Fatal(err)
		}
		hexPart, ok := strings.CutPrefix(info.ID, "p-")
		raw, err := hex.DecodeString(hexPart)
		if !ok || err != nil || len(raw) < 16 {
			t.Fatalf("pairing id %q is not p- and at least 128 random bits", info.ID)
		}
		if seen[info.ID] {
			t.Fatalf("pairing id %q repeated", info.ID)
		}
		seen[info.ID] = true
	}
}

// Accepting a manual pairing takes the code the player shows. A wrong
// code binds nobody, and after maxCodeAttempts wrong codes the pairing is
// rejected, so the code cannot be searched (🎯T286).
func TestConfirmPairingNeedsThePlayersCode(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	info, cer, player, code := h.startManual(t, ctx)

	if _, err := h.backend.ConfirmPairing(info.ID, ""); err == nil {
		t.Fatal("ConfirmPairing accepted an empty code")
	}
	for i := 1; i < maxCodeAttempts; i++ {
		if _, err := h.backend.ConfirmPairing(info.ID, wrongCode(code)); !errors.Is(err, ErrWrongCode) {
			t.Fatalf("wrong code %d: %v", i, err)
		}
		if st, _ := h.backend.PairingStatus(ctx, info.ID, "", 0); st.State != PairCode {
			t.Fatalf("after wrong code %d the pairing is %s", i, st.State)
		}
	}
	h.requireOnlyBound(t, player)

	// The last allowed wrong code rejects the pairing, on both sides.
	if _, err := h.backend.ConfirmPairing(info.ID, wrongCode(code)); !errors.Is(err, ErrWrongCode) {
		t.Fatalf("final wrong code: %v", err)
	}
	if _, err := cer.Confirm(ctx); !errors.Is(err, pairing.ErrRejected) {
		t.Fatalf("player's confirm after %d wrong codes: %v", maxCodeAttempts, err)
	}
	if st, _ := h.backend.PairingStatus(ctx, info.ID, PairCode, 10*time.Second); st.State != PairRejected {
		t.Fatalf("after %d wrong codes: %+v", maxCodeAttempts, st)
	}
	// The right code is too late now.
	if _, err := h.backend.ConfirmPairing(info.ID, code); err == nil {
		t.Fatal("a pairing rejected for wrong codes accepted the right one")
	}
	h.requireOnlyBound(t, player)
}

// The right code, typed with the spacing a person might use, binds.
func TestConfirmPairingAcceptsTheCodeAsTyped(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	info, cer, player, code := h.startManual(t, ctx)
	if _, err := h.backend.ConfirmPairing(info.ID, wrongCode(code)); !errors.Is(err, ErrWrongCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if _, err := h.backend.ConfirmPairing(info.ID, " "+code[:3]+" "+code[3:]+" "); err != nil {
		t.Fatalf("right code after one typo: %v", err)
	}
	if _, err := cer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	peer := crypto.InstanceIDFromPublicKey(player.PublicKey())
	waitFor(t, 10*time.Second, "player bound", func() bool { return h.backend.store.has(peer) })
	h.requireOnlyBound(t, newPlayerIdentity(t), peer)
}
