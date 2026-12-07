// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/pigeon"
	"github.com/marcelocantos/pigeon/crypto"
	"github.com/marcelocantos/pigeon/pairing"

	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/pigeonback"
	"github.com/marcelocantos/spyder/internal/pigeonback/pigeontest"
	"github.com/marcelocantos/spyder/internal/streamrelay"
)

// The pairing verbs (🎯T266), driven through Dispatch against a real
// pigeon backend and the real relay library on loopback.

type pairingRig struct {
	h        *Handler
	tls      *tls.Config
	stateDir string
	ctx      context.Context // the caller's context; nil means an untrusted caller
}

// dispatch runs a verb as the rig's caller.
func (r *pairingRig) dispatch(t *testing.T, verb string, args map[string]any) callToolResultForTest {
	t.Helper()
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := r.h.Dispatch(ctx, verb, args)
	if err != nil {
		t.Fatalf("Dispatch(%s) err = %v", verb, err)
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var out callToolResultForTest
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	return out
}

func newPairingRig(t *testing.T) *pairingRig {
	t.Helper()
	relayURL, clientTLS := pigeontest.StartRelay(t)
	r := &pairingRig{h: newTestHandler(t), tls: clientTLS, stateDir: t.TempDir()}
	b, err := pigeonback.New(pigeonback.Config{
		StreamRelay: streamrelay.New(), StateDir: r.stateDir, RelayURL: relayURL, TLS: clientTLS,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	r.h.SetPigeon(b)
	r.waitFor(t, "backend registered with the relay", func() bool {
		return r.call(t, "pairings", nil)["registered"] == true
	})
	return r
}

func (r *pairingRig) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// call dispatches a pairing verb that must succeed and decodes its JSON.
func (r *pairingRig) call(t *testing.T, verb string, args map[string]any) map[string]any {
	t.Helper()
	out, _ := r.callBody(t, verb, args)
	return out
}

// callBody is call, also returning the reply text as sent.
func (r *pairingRig) callBody(t *testing.T, verb string, args map[string]any) (map[string]any, string) {
	t.Helper()
	res := r.dispatch(t, verb, args)
	body := resultText(t, &res)
	if res.IsError {
		t.Fatalf("%s %v failed: %s", verb, args, body)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%s returned non-JSON %q: %v", verb, body, err)
	}
	return out, body
}

// refused dispatches a pairing verb that must fail and returns its message.
func (r *pairingRig) refused(t *testing.T, verb string, args map[string]any) string {
	t.Helper()
	res := r.dispatch(t, verb, args)
	body := resultText(t, &res)
	if !res.IsError {
		t.Fatalf("%s %v succeeded: %s", verb, args, body)
	}
	return body
}

// begin calls pair_player and returns its result; the token and QR code
// must be there, since no other verb gives them out.
func (r *pairingRig) begin(t *testing.T, args map[string]any) (out map[string]any, id, token string) {
	t.Helper()
	out = r.call(t, "pair_player", args)
	id, _ = out["pairing_id"].(string)
	token, _ = out["token"].(string)
	qr, _ := out["qr"].(string)
	if id == "" || token == "" || qr == "" || out["state"] != pigeonback.PairWaitingForPlayer {
		t.Fatalf("pair_player: %v", out)
	}
	return out, id, token
}

// callNoToken is call for the verbs that must never repeat the bearer
// token: neither the field, nor the QR code that encodes it, nor the token
// text anywhere in the reply.
func (r *pairingRig) callNoToken(t *testing.T, token, verb string, args map[string]any) map[string]any {
	t.Helper()
	out, body := r.callBody(t, verb, args)
	if strings.Contains(body, token) {
		t.Fatalf("%s repeated the pairing token: %s", verb, body)
	}
	for _, field := range []string{"token", "qr"} {
		if v, ok := out[field]; ok {
			t.Fatalf("%s returned %s=%q", verb, field, v)
		}
	}
	return out
}

// initiate runs the player's side of the ceremony up to its code.
func (r *pairingRig) initiate(t *testing.T, ctx context.Context, token string) (crypto.Identity, *pairing.Ceremony, string) {
	t.Helper()
	id, err := crypto.NewFileIdentity(filepath.Join(t.TempDir(), "player.json"))
	if err != nil {
		t.Fatal(err)
	}
	cer, err := pairing.Initiate(ctx, &pairing.InitiateArgs{Rendezvous: token, Identity: id, TLS: r.tls})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cer.Close() })
	code, err := cer.Code(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return id, cer, code
}

func (r *pairingRig) bindings(t *testing.T) []any {
	t.Helper()
	list, ok := r.call(t, "pairings", nil)["bindings"].([]any)
	if !ok {
		t.Fatal("pairings has no bindings array")
	}
	return list
}

func TestPairingVerbsBindAndRevokeAPlayer(t *testing.T) {
	r := newPairingRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if st := r.call(t, "pairings", nil); st["enabled"] != true || len(r.bindings(t)) != 0 {
		t.Fatalf("pairings before any pairing: %v", st)
	}

	_, id, token := r.begin(t, nil)

	// Before a player arrives the backend still holds the token; status
	// must not hand it to whoever asks.
	st := r.callNoToken(t, token, "pair_status", map[string]any{"pairing_id": id})
	if st["state"] != pigeonback.PairWaitingForPlayer || st["auto_confirm"] != false {
		t.Fatalf("pair_status before the player: %v", st)
	}

	playerID, cer, playerCode := r.initiate(t, ctx, token)
	peer := crypto.InstanceIDFromPublicKey(playerID.PublicKey())

	st = r.callNoToken(t, token, "pair_status", map[string]any{
		"pairing_id": id, "after": pigeonback.PairWaitingForPlayer, "wait_ms": 10000.0,
	})
	// spyder does not say the code: the operator reads it off the player
	// (🎯T286).
	if _, shown := st["code"]; st["state"] != pigeonback.PairCode || shown {
		t.Fatalf("pair_status after the handshake: %v; the player shows %s", st, playerCode)
	}
	if n := len(r.bindings(t)); n != 0 {
		t.Fatalf("%d bindings before anyone confirmed", n)
	}

	r.callNoToken(t, token, "pair_confirm", map[string]any{"pairing_id": id, "code": playerCode})
	rec, err := cer.Confirm(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for st["state"] != pigeonback.PairPaired {
		st = r.callNoToken(t, token, "pair_status", map[string]any{
			"pairing_id": id, "after": st["state"], "wait_ms": 10000.0,
		})
		if s := st["state"]; s == pigeonback.PairRejected || s == pigeonback.PairFailed || s == pigeonback.PairExpired {
			t.Fatalf("pairing ended %v", st)
		}
	}
	if st["peer_id"] != peer {
		t.Fatalf("paired peer %v, want %s", st["peer_id"], peer)
	}

	list := r.bindings(t)
	if len(list) != 1 {
		t.Fatalf("pairings after pairing: %v", list)
	}
	if b := list[0].(map[string]any); b["peer_id"] != peer || b["connected"] != 0.0 {
		t.Fatalf("binding %v, want %s with no live session", b, peer)
	}

	// The bound player connects, and pairings counts its session.
	sess, err := pigeon.Connect(ctx, &pigeon.ConnectArgs{Record: rec, Identity: playerID, TLS: r.tls})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	r.waitFor(t, "pairings to count the live session", func() bool {
		return r.bindings(t)[0].(map[string]any)["connected"] == 1.0
	})

	// Revoking a player that was never bound says so and changes nothing.
	if msg := r.refused(t, "pairing_revoke", map[string]any{"peer_id": "nobody"}); !strings.Contains(msg, "no such binding") {
		t.Errorf("revoking an unknown player: %s", msg)
	}
	if n := len(r.bindings(t)); n != 1 {
		t.Fatalf("%d bindings after revoking an unknown player", n)
	}

	if out := r.call(t, "pairing_revoke", map[string]any{"peer_id": peer}); out["revoked"] != peer {
		t.Fatalf("pairing_revoke: %v", out)
	}
	select {
	case <-sess.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the revoked player's session is still live")
	}
	if n := len(r.bindings(t)); n != 0 {
		t.Fatalf("%d bindings after revoke", n)
	}
	r.refused(t, "pairing_revoke", map[string]any{"peer_id": peer})
}

// The operator answers "no" when the player in hand does not show the code
// spyder shows. Nothing may be stored, on either side.
func TestPairConfirmNoBindsNobody(t *testing.T) {
	r := newPairingRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	_, id, token := r.begin(t, nil)

	// No decision is possible before there is a code to compare.
	r.refused(t, "pair_confirm", map[string]any{"pairing_id": id, "code": "123456"})
	r.refused(t, "pair_confirm", map[string]any{"pairing_id": id, "accept": false})

	_, cer, code := r.initiate(t, ctx, token)
	st := r.callNoToken(t, token, "pair_status", map[string]any{
		"pairing_id": id, "after": pigeonback.PairWaitingForPlayer, "wait_ms": 10000.0,
	})
	if st["state"] != pigeonback.PairCode {
		t.Fatalf("pair_status after the handshake: %v", st)
	}

	// A yes without the player's code decides nothing (a bare accept was
	// enough before 🎯T286), and neither does a call for a pairing that does
	// not exist.
	for _, args := range []map[string]any{{"pairing_id": id}, {"pairing_id": id, "accept": true}} {
		if msg := r.refused(t, "pair_confirm", args); !strings.Contains(msg, "code is required") {
			t.Errorf("pair_confirm %v: %s", args, msg)
		}
	}
	r.refused(t, "pair_confirm", map[string]any{"pairing_id": id + "-other", "code": code})
	r.refused(t, "pair_status", map[string]any{"pairing_id": id + "-other"})
	if st := r.call(t, "pair_status", map[string]any{"pairing_id": id}); st["state"] != pigeonback.PairCode {
		t.Fatalf("an undecided pairing moved to %v", st)
	}

	r.callNoToken(t, token, "pair_confirm", map[string]any{"pairing_id": id, "accept": false})
	if _, err := cer.Confirm(ctx); !errors.Is(err, pairing.ErrRejected) {
		t.Fatalf("the player's confirm after the operator's no: %v", err)
	}
	st = r.callNoToken(t, token, "pair_status", map[string]any{
		"pairing_id": id, "after": pigeonback.PairCode, "wait_ms": 10000.0,
	})
	if st["state"] != pigeonback.PairRejected {
		t.Fatalf("pair_status after the operator's no: %v", st)
	}
	if _, ok := st["peer_id"]; ok {
		t.Fatalf("a rejected pairing names a peer: %v", st)
	}

	// A yes after the no is refused and binds nobody.
	r.refused(t, "pair_confirm", map[string]any{"pairing_id": id, "code": code})
	if n := len(r.bindings(t)); n != 0 {
		t.Fatalf("%d bindings after a rejected pairing", n)
	}
	if _, err := os.Stat(pigeonback.BindingsPath(r.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("bindings.json exists after a rejected pairing (stat: %v)", err)
	}
}

// auto_confirm is the only way to bind without pair_confirm, and only when
// pair_player asked for it as a trusted local caller.
func TestPairPlayerAutoConfirm(t *testing.T) {
	r := newPairingRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	r.ctx = localauth.WithTrusted(context.Background())
	out, id, token := r.begin(t, map[string]any{"auto_confirm": true})
	r.ctx = nil
	if out["auto_confirm"] != true {
		t.Fatalf("pair_player auto_confirm=true: %v", out)
	}
	playerID, cer, playerCode := r.initiate(t, ctx, token)
	if _, err := cer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	st := map[string]any{"state": pigeonback.PairWaitingForPlayer}
	for st["state"] != pigeonback.PairPaired {
		st = r.callNoToken(t, token, "pair_status", map[string]any{
			"pairing_id": id, "after": st["state"], "wait_ms": 10000.0,
		})
		if s := st["state"]; s == pigeonback.PairRejected || s == pigeonback.PairFailed || s == pigeonback.PairExpired {
			t.Fatalf("pairing ended %v", st)
		}
	}
	if st["code"] != playerCode || st["peer_id"] != crypto.InstanceIDFromPublicKey(playerID.PublicKey()) {
		t.Fatalf("paired %v; the player shows %s", st, playerCode)
	}
	// There was never a decision to give.
	r.refused(t, "pair_confirm", map[string]any{"pairing_id": id, "accept": false})
	if n := len(r.bindings(t)); n != 1 {
		t.Fatalf("%d bindings after an auto-confirmed pairing", n)
	}
}

func TestPairingVerbsWithoutABackend(t *testing.T) {
	r := &pairingRig{h: newTestHandler(t)}
	if st := r.call(t, "pairings", nil); st["enabled"] != false || len(r.bindings(t)) != 0 {
		t.Fatalf("pairings with no backend: %v", st)
	}
	for verb, args := range map[string]map[string]any{
		"pair_player":    nil,
		"pair_status":    {"pairing_id": "p1-1"},
		"pair_confirm":   {"pairing_id": "p1-1", "code": "123456"},
		"pairing_revoke": {"peer_id": "nobody"},
	} {
		if msg := r.refused(t, verb, args); !strings.Contains(msg, "pigeon is disabled") {
			t.Errorf("%s with no backend: %s", verb, msg)
		}
	}
}

// When the pigeon state cannot be loaded, the verbs say that, with the cause,
// rather than blaming a missing relay (🎯T287).
func TestPairingVerbsWhenThePigeonStateIsDamaged(t *testing.T) {
	r := &pairingRig{h: newTestHandler(t)}
	r.h.SetPigeonUnavailable(errors.New("pigeon is unavailable: its state in /x cannot be loaded: parse bindings.json: unexpected end of JSON input"))

	st := r.call(t, "pairings", nil)
	if st["enabled"] != false || !strings.Contains(st["error"].(string), "parse bindings.json") {
		t.Fatalf("pairings with damaged state: %v", st)
	}
	for verb, args := range map[string]map[string]any{
		"pair_player":    nil,
		"pair_status":    {"pairing_id": "p1-1"},
		"pair_confirm":   {"pairing_id": "p1-1", "code": "123456"},
		"pairing_revoke": {"peer_id": "nobody"},
	} {
		msg := r.refused(t, verb, args)
		if strings.Contains(msg, "no relay configured") || !strings.Contains(msg, "parse bindings.json") {
			t.Errorf("%s with damaged state: %s", verb, msg)
		}
	}
}

// A caller that can reach the daemon but has not shown the local-auth
// credential (any MCP client, a REST caller without the header) cannot bind
// a player without a human: auto_confirm is refused, the reply says why,
// and no pairing is started (🎯T286).
func TestPairPlayerAutoConfirmNeedsATrustedCaller(t *testing.T) {
	r := newPairingRig(t)
	for _, auto := range []any{true, "true", "1"} {
		msg := r.refused(t, "pair_player", map[string]any{"auto_confirm": auto})
		if !strings.Contains(msg, "auto_confirm refused") || !strings.Contains(msg, "spyder pair --auto-confirm") {
			t.Errorf("auto_confirm=%v from an untrusted caller: %s", auto, msg)
		}
		if strings.Contains(msg, "token") && strings.Contains(msg, "pairing_id") {
			t.Errorf("the refusal looks like a pairing: %s", msg)
		}
	}
	// Without auto_confirm the same caller may start a manual pairing; it
	// is the code check that keeps it from completing one alone.
	r.begin(t, nil)
}

// pair_confirm accepts only the code the player shows; a wrong code binds
// nobody, and a numeric code (JSON or Starlark) is read as typed.
func TestPairConfirmChecksThePlayersCode(t *testing.T) {
	r := newPairingRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	_, id, token := r.begin(t, nil)
	playerID, cer, code := r.initiate(t, ctx, token)
	r.callNoToken(t, token, "pair_status", map[string]any{
		"pairing_id": id, "after": pigeonback.PairWaitingForPlayer, "wait_ms": 10000.0,
	})
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	if msg := r.refused(t, "pair_confirm", map[string]any{"pairing_id": id, "code": wrong}); !strings.Contains(msg, "does not match") {
		t.Errorf("pair_confirm with a wrong code: %s", msg)
	}
	if n := len(r.bindings(t)); n != 0 {
		t.Fatalf("%d bindings after a wrong code", n)
	}
	if st := r.call(t, "pair_status", map[string]any{"pairing_id": id}); st["state"] != pigeonback.PairCode {
		t.Fatalf("one wrong code ended the pairing: %v", st)
	}
	n, err := strconv.Atoi(code)
	if err != nil {
		t.Fatalf("player code %q is not numeric", code)
	}
	r.callNoToken(t, token, "pair_confirm", map[string]any{"pairing_id": id, "code": float64(n)})
	if _, err := cer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	peer := crypto.InstanceIDFromPublicKey(playerID.PublicKey())
	r.waitFor(t, "the player bound", func() bool {
		list := r.bindings(t)
		return len(list) == 1 && list[0].(map[string]any)["peer_id"] == peer
	})
}
