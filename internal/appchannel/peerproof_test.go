// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const testNonce = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func testPeerKey() ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed([]byte("spyder peer proof test seed 32b!"))
}

func ackOf(t *testing.T, env *Envelope, err error) HelloAck {
	t.Helper()
	if err != nil || env.Error != nil {
		t.Fatalf("hello: %v %+v", err, env)
	}
	var ack HelloAck
	if err := UnpackParams(env.Result, &ack); err != nil {
		t.Fatal(err)
	}
	return ack
}

func checkProof(t *testing.T, p *PeerProof, role, bundle string) {
	t.Helper()
	if p == nil {
		t.Fatal("no proof in the ack")
	}
	if p.Role != role {
		t.Fatalf("role %q, want %q", p.Role, role)
	}
	sig, err := hex.DecodeString(p.Sig)
	if err != nil || !ed25519.Verify(testPeerKey().Public().(ed25519.PublicKey), peerStatement(role, bundle, testNonce), sig) {
		t.Fatalf("signature does not verify (%v)", err)
	}
}

// The ack signs the app's nonce, and names the connection for what it is:
// only a peer the tailnet proved gets the role that may open a microphone.
func TestAckProvesSpyderByRole(t *testing.T) {
	src := func() (ed25519.PrivateKey, error) { return testPeerKey(), nil }
	hello := Hello{AppName: "g", BundleID: "com.example.g", Nonce: testNonce}
	for peer, role := range map[string]string{
		"tailnet:phone.example.ts.net": RoleDialInTailnet,
		DialInLoopback:                 RoleDialInLocal,
		"lan:192.0.2.7":                RoleDialInLocal,
	} {
		m, _, addr := startDialInForTest(t, asPeer(peer))
		m.SetPeerKey(src)
		env, err := dialHello(t, addr, hello)
		checkProof(t, ackOf(t, env, err).Proof, role, "com.example.g")
	}
	m := NewManager()
	t.Cleanup(m.Close)
	m.SetPeerKey(src)
	l, err := m.GetOrCreateListener(AppKey{DeviceID: "D", BundleID: "com.example.g"})
	if err != nil {
		t.Fatal(err)
	}
	env, err := dialHello(t, l.listener.Addr().String(), hello)
	checkProof(t, ackOf(t, env, err).Proof, RoleLaunch, "com.example.g")
}

// An app that asks nothing, a nonce that is not one, and a spyder without a
// key each get an ack without a proof, never a refused hello.
func TestAckWithoutProof(t *testing.T) {
	good := func() (ed25519.PrivateKey, error) { return testPeerKey(), nil }
	bad := func() (ed25519.PrivateKey, error) { return nil, errors.New("unreadable") }
	for name, c := range map[string]struct {
		src   PeerKeySource
		nonce string
	}{
		"no nonce":       {good, ""},
		"short nonce":    {good, "00ff"},
		"nonce and more": {good, testNonce + "\n"},
		"no key source":  {nil, testNonce},
		"key unreadable": {bad, testNonce},
	} {
		m, _, addr := startDialInForTest(t, asPeer("tailnet:phone.example.ts.net"))
		m.SetPeerKey(c.src)
		env, err := dialHello(t, addr, Hello{AppName: "g", BundleID: "com.example.g", Nonce: c.nonce})
		if p := ackOf(t, env, err).Proof; p != nil {
			t.Errorf("%s: proof %+v", name, p)
		}
	}
}

// The statement and signature ge's src/peer_proof_test.cpp checks too: the
// two sides cannot drift apart unseen.
func TestPeerProofVector(t *testing.T) {
	const wantKey = "67362bc263cdb75b4325aade6fa12c7a512de80070edd785ef2f546bba3a0814"
	const wantSig = "d5c35d4a482ab90ddaa5bb3560009b133fed19f782ded53a8cec4b16476646949ac620b523ccae130fd7ed5085742c261fe9e1c090051971b9e6d63d0795a700"
	if got := PublicPeerKey(testPeerKey()); got != wantKey {
		t.Errorf("public key %s", got)
	}
	sig := hex.EncodeToString(ed25519.Sign(testPeerKey(), peerStatement(RoleDialInTailnet, "com.example.g", testNonce)))
	if sig != wantSig {
		t.Errorf("signature %s", sig)
	}
}

func TestEnsurePeerKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	path := filepath.Join(dir, "app-channel-key")
	// A build and the daemon racing to be first end with one key.
	var wg sync.WaitGroup
	keys := make([]string, 8)
	for i := range keys {
		wg.Go(func() {
			k, err := EnsurePeerKey(path)
			if err != nil {
				t.Error(err)
				return
			}
			keys[i] = PublicPeerKey(k)
		})
	}
	wg.Wait()
	for _, k := range keys {
		if k != keys[0] || len(k) != 64 {
			t.Fatalf("keys differ: %v", keys)
		}
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file %v %v", fi, err)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 1 {
		t.Fatalf("files left behind: %v", left)
	}
	// A key others can read, or that is not one, is an error and stays.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsurePeerKey(path); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("readable by others: %v", err)
	}
	if err := errors.Join(os.Chmod(path, 0o600), os.WriteFile(path, []byte("not a key\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsurePeerKey(path); err == nil {
		t.Fatal("a malformed key was accepted or replaced")
	}
	if b, _ := os.ReadFile(path); string(b) != "not a key\n" {
		t.Fatalf("the file was rewritten: %q", b)
	}
}
