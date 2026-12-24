// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package passkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testCred = "the-local-credential"
	testPort = "3030"
)

// ceremony is one response as a browser would send it, with the parts a
// forger might get wrong.
type ceremony struct {
	kind, challenge, origin, rpID string
	flags                         byte
	crossOrigin                   bool
	key                           *ecdsa.PrivateKey
}

func (c ceremony) response(t *testing.T) Response {
	t.Helper()
	client, _ := json.Marshal(map[string]any{"type": c.kind, "challenge": c.challenge, "origin": c.origin, "crossOrigin": c.crossOrigin})
	rp := sha256.Sum256([]byte(c.rpID))
	auth := append(rp[:], c.flags, 0, 0, 0, 0)
	spki, err := x509.MarshalPKIXPublicKey(&c.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, auth...), hash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, c.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return Response{ID: "a2V5", ClientData: b64.EncodeToString(client), AuthData: b64.EncodeToString(auth),
		PublicKey: b64.EncodeToString(spki), Signature: b64.EncodeToString(sig)}
}

func post(h http.HandlerFunc, body any) (int, map[string]any) {
	data, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(data))))
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func challengeFrom(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	code, out := post(h, nil)
	if code != http.StatusOK {
		t.Fatalf("challenge: %d %v", code, out)
	}
	return out["challenge"].(string)
}

// Only an assertion that is right in every part, from the registered key,
// over a fresh unlock challenge, gets the credential.
func TestUnlockRefusesEveryForgery(t *testing.T) {
	owner, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	s := New(filepath.Join(t.TempDir(), "passkeys.json"), testCred)

	if code, _ := post(s.Challenge, nil); code != http.StatusNotFound {
		t.Fatalf("a service not enabled issued a challenge: %d", code)
	}
	s.Enable(testPort)
	good := func(kind string, h http.HandlerFunc) ceremony {
		return ceremony{kind: kind, challenge: challengeFrom(t, h), origin: "http://localhost:" + testPort,
			rpID: RPID, flags: flagUserPresent | flagUserVerified, key: owner}
	}
	if code, out := post(s.Register, good(typeCreate, s.RegisterChallenge).response(t)); code != http.StatusOK {
		t.Fatalf("register: %d %v", code, out)
	}

	for name, spoil := range map[string]func(*ceremony){
		"another local page":   func(c *ceremony) { c.origin = "http://localhost:9999" },
		"the IP origin":        func(c *ceremony) { c.origin = "http://127.0.0.1:" + testPort },
		"another site's RP":    func(c *ceremony) { c.rpID = "example.com" },
		"user not verified":    func(c *ceremony) { c.flags = flagUserPresent },
		"user not present":     func(c *ceremony) { c.flags = flagUserVerified },
		"cross-origin frame":   func(c *ceremony) { c.crossOrigin = true },
		"a registration":       func(c *ceremony) { c.kind = typeCreate },
		"a made-up challenge":  func(c *ceremony) { c.challenge = "bm9wZQ" },
		"registration's nonce": func(c *ceremony) { c.challenge = challengeFrom(t, s.RegisterChallenge) },
		"somebody else's key":  func(c *ceremony) { c.key = other },
	} {
		c := good(typeGet, s.Challenge)
		spoil(&c)
		code, out := post(s.Unlock, c.response(t))
		if code != http.StatusForbidden || out["credential"] != nil {
			t.Errorf("%s: %d %v, want a refusal", name, code, out)
		}
	}

	in := good(typeGet, s.Challenge).response(t)
	if code, out := post(s.Unlock, in); code != http.StatusOK || out["credential"] != testCred {
		t.Fatalf("unlock: %d %v", code, out)
	}
	if code, _ := post(s.Unlock, in); code != http.StatusForbidden {
		t.Errorf("a replayed assertion: %d, want a refusal", code)
	}
}
