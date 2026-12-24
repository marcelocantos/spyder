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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/localauth"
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

// daemon is a Service on files of its own, behind the credential check.
type daemon struct {
	*Service
	dir, cred string
	sessions  *localauth.Sessions
}

func start(dir, cred string) daemon {
	sessions := localauth.NewSessions(filepath.Join(dir, "sessions.json"), cred)
	s := New(&Args{Path: filepath.Join(dir, "passkeys.json"), EnrolPath: filepath.Join(dir, "enrol"), Credential: cred, Sessions: sessions})
	return daemon{s, dir, cred, sessions}
}

// call posts body to h as a caller that shows auth.
func (d daemon) call(h http.HandlerFunc, auth string, body any) (int, map[string]any) {
	return post(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(localauth.Header, auth)
		localauth.Middleware(d.cred, d.sessions, h).ServeHTTP(w, r)
	}, body)
}

// trusts reports whether an owner route would accept token.
func (d daemon) trusts(token string) bool {
	ok := false
	d.call(func(_ http.ResponseWriter, r *http.Request) { ok = localauth.Trusted(r.Context()) }, token, nil)
	return ok
}

// open is `spyder dashboard` and its page: a session, which may register a
// key when the enrolment file is written.
func (d daemon) open(t *testing.T, enrol bool) string {
	t.Helper()
	body := map[string]string{}
	if enrol {
		body["enrol"], _ = localauth.NewSecret()
		if err := localauth.WritePrivate(filepath.Join(d.dir, "enrol"), []byte(body["enrol"])); err != nil {
			t.Fatal(err)
		}
	}
	code, out := d.call(d.Ticket, d.cred, body)
	if code != http.StatusOK {
		t.Fatalf("ticket: %d %v", code, out)
	}
	code, out = post(d.Redeem, map[string]any{"ticket": out["ticket"]})
	if code != http.StatusOK {
		t.Fatalf("redeem: %d %v", code, out)
	}
	return out["session"].(string)
}

func (d daemon) sign(t *testing.T, kind, challenge string, key *ecdsa.PrivateKey) Response {
	return ceremony{kind: kind, challenge: challenge, origin: "http://localhost:" + testPort,
		rpID: RPID, flags: flagUserPresent | flagUserVerified, key: key}.response(t)
}

func (d daemon) register(t *testing.T, session string, key *ecdsa.PrivateKey) int {
	t.Helper()
	code, out := d.call(d.RegisterChallenge, session, nil)
	if code != http.StatusOK {
		return code
	}
	code, _ = d.call(d.Register, session, d.sign(t, typeCreate, out["challenge"].(string), key))
	return code
}

func (d daemon) unlock(t *testing.T, key *ecdsa.PrivateKey) (int, string) {
	t.Helper()
	code, out := post(d.Unlock, d.sign(t, typeGet, challengeFrom(t, d.Challenge), key))
	token, _ := out["session"].(string)
	return code, token
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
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
// over a fresh unlock challenge, gets a session.
func TestUnlockRefusesEveryForgery(t *testing.T) {
	owner, other := newKey(t), newKey(t)
	s := start(t.TempDir(), testCred)

	if code, _ := post(s.Challenge, nil); code != http.StatusNotFound {
		t.Fatalf("a service not enabled issued a challenge: %d", code)
	}
	s.Enable(testPort)
	good := func(kind string, h http.HandlerFunc) ceremony {
		return ceremony{kind: kind, challenge: challengeFrom(t, h), origin: "http://localhost:" + testPort,
			rpID: RPID, flags: flagUserPresent | flagUserVerified, key: owner}
	}
	if code := s.register(t, s.open(t, true), owner); code != http.StatusOK {
		t.Fatalf("register: %d", code)
	}

	for name, spoil := range map[string]func(*ceremony){
		"another local page":  func(c *ceremony) { c.origin = "http://localhost:9999" },
		"the IP origin":       func(c *ceremony) { c.origin = "http://127.0.0.1:" + testPort },
		"another site's RP":   func(c *ceremony) { c.rpID = "example.com" },
		"user not verified":   func(c *ceremony) { c.flags = flagUserPresent },
		"user not present":    func(c *ceremony) { c.flags = flagUserVerified },
		"cross-origin frame":  func(c *ceremony) { c.crossOrigin = true },
		"a registration":      func(c *ceremony) { c.kind = typeCreate },
		"a made-up challenge": func(c *ceremony) { c.challenge = "bm9wZQ" },
		"registration's nonce": func(c *ceremony) {
			_, out := s.call(s.RegisterChallenge, s.open(t, true), nil)
			c.challenge = out["challenge"].(string)
		},
		"somebody else's key": func(c *ceremony) { c.key = other },
	} {
		c := good(typeGet, s.Challenge)
		spoil(&c)
		code, out := post(s.Unlock, c.response(t))
		if code != http.StatusForbidden || out["session"] != nil {
			t.Errorf("%s: %d %v, want a refusal", name, code, out)
		}
	}

	in := good(typeGet, s.Challenge).response(t)
	code, out := post(s.Unlock, in)
	token, _ := out["session"].(string)
	if code != http.StatusOK || token == testCred || !s.trusts(token) {
		t.Fatalf("unlock: %d, a session of its own that works: %v", code, s.trusts(token))
	}
	if code, _ := post(s.Unlock, in); code != http.StatusForbidden {
		t.Errorf("a replayed assertion: %d, want a refusal", code)
	}
}

// B1: a new credential ends every key and session made under the old one,
// and the page is told of no key, so it can offer to set one up again.
func TestRotationEndsKeysAndSessions(t *testing.T) {
	dir, key := t.TempDir(), newKey(t)
	a := start(dir, "credential-a")
	a.Enable(testPort)
	if code := a.register(t, a.open(t, true), key); code != http.StatusOK {
		t.Fatalf("register: %d", code)
	}
	_, token := a.unlock(t, key)

	// The same daemon restarted keeps both.
	again := start(dir, "credential-a")
	again.Enable(testPort)
	if code, _ := again.unlock(t, key); code != http.StatusOK || !again.trusts(token) {
		t.Fatalf("after a restart: unlock %d, session lives %v", code, again.trusts(token))
	}

	b := start(dir, "credential-b")
	b.Enable(testPort)
	if code, got := b.unlock(t, key); code != http.StatusForbidden || got != "" {
		t.Errorf("a key registered under the old credential unlocked: %d", code)
	}
	if b.trusts(token) {
		t.Error("a session made under the old credential still works")
	}
	if _, out := post(b.Status, nil); len(out["ids"].([]any)) != 0 {
		t.Errorf("status still names the old key: %v", out)
	}
}

// Registering takes a page `spyder dashboard` just opened. The credential,
// a session, or a code asked for with a guessed nonce is not enough, and
// one enrolment registers one key.
func TestRegistrationNeedsTheOwnersFile(t *testing.T) {
	d := start(t.TempDir(), testCred)
	d.Enable(testPort)
	file := filepath.Join(d.dir, "enrol")

	if code := d.register(t, d.cred, newKey(t)); code != http.StatusForbidden {
		t.Errorf("the credential alone: %d", code)
	}
	if code := d.register(t, d.open(t, false), newKey(t)); code != http.StatusForbidden {
		t.Errorf("a session with no enrolment: %d", code)
	}

	owner := d.open(t, true)
	// While the owner's file is there, somebody with the leaked credential
	// asks for a code without knowing what it says.
	guess, _ := localauth.NewSecret()
	_, out := d.call(d.Ticket, d.cred, map[string]string{"enrol": guess})
	_, out = post(d.Redeem, map[string]any{"ticket": out["ticket"]})
	if code := d.register(t, out["session"].(string), newKey(t)); code != http.StatusForbidden {
		t.Errorf("a guessed nonce: %d", code)
	}
	// Another session cannot use the owner's challenge.
	_, ch := d.call(d.RegisterChallenge, owner, nil)
	if code, _ := d.call(d.Register, out["session"].(string), d.sign(t, typeCreate, ch["challenge"].(string), newKey(t))); code != http.StatusForbidden {
		t.Errorf("another session's challenge: %d", code)
	}

	if code := d.register(t, owner, newKey(t)); code != http.StatusOK {
		t.Fatalf("the owner's page: %d", code)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the enrolment file outlived the registration: %v", err)
	}
	if code := d.register(t, owner, newKey(t)); code != http.StatusForbidden {
		t.Errorf("a second key on one enrolment: %d", code)
	}

	// An old file proves nothing.
	owner = d.open(t, true)
	old := time.Now().Add(-enrolLife - time.Minute)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	if code := d.register(t, owner, newKey(t)); code != http.StatusForbidden {
		t.Errorf("a stale enrolment: %d", code)
	}
}

// Anybody may ask for unlock challenges; asking for many does not lose the
// owner's registration.
func TestUnlockChallengesDoNotEvictARegistration(t *testing.T) {
	d := start(t.TempDir(), testCred)
	d.Enable(testPort)
	owner := d.open(t, true)
	_, out := d.call(d.RegisterChallenge, owner, nil)
	for range 3 * maxCodes {
		challengeFrom(t, d.Challenge)
	}
	if code, out := d.call(d.Register, owner, d.sign(t, typeCreate, out["challenge"].(string), newKey(t))); code != http.StatusOK {
		t.Fatalf("register: %d %v", code, out)
	}
}

// Removing a key ends what it opened, and only that.
func TestRemoveKeyEndsItsSessions(t *testing.T) {
	d := start(t.TempDir(), testCred)
	d.Enable(testPort)
	key, owner := newKey(t), d.open(t, true)
	if code := d.register(t, owner, key); code != http.StatusOK {
		t.Fatalf("register: %d", code)
	}
	_, token := d.unlock(t, key)
	_, out := d.call(d.Keys, owner, nil)
	listed := out["keys"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["added"] == nil || listed[0].(map[string]any)["public_key"] != nil {
		t.Fatalf("keys: %v", out)
	}
	if code, out := d.call(d.Remove, owner, map[string]any{"id": listed[0].(map[string]any)["id"]}); code != http.StatusOK {
		t.Fatalf("remove: %d %v", code, out)
	}
	if code, _ := d.unlock(t, key); code != http.StatusForbidden {
		t.Errorf("a removed key unlocked: %d", code)
	}
	if d.trusts(token) {
		t.Error("the removed key's session still works")
	}
	if !d.trusts(owner) {
		t.Error("the session that removed it was ended too")
	}
}

// A code dies after its life, and codes work with passkeys off, when the
// status says why they are.
func TestTicketLifeAndPasskeysOff(t *testing.T) {
	d := start(t.TempDir(), testCred)
	d.Disable("the reason")
	if !d.trusts(d.open(t, false)) {
		t.Error("a code opened no session while passkeys are off")
	}
	if _, out := post(d.Status, nil); out["available"] != false || out["reason"] != "the reason" {
		t.Errorf("status: %v", out)
	}
	d.tickets.life = -time.Second
	_, out := d.call(d.Ticket, d.cred, map[string]string{})
	if code, _ := post(d.Redeem, map[string]any{"ticket": out["ticket"]}); code != http.StatusForbidden {
		t.Errorf("an expired code: %d", code)
	}
}

// What a stranger is told about a broken key file names no path.
func TestErrorsNameNoPath(t *testing.T) {
	d := start(t.TempDir(), testCred)
	d.Enable(testPort)
	if err := os.WriteFile(filepath.Join(d.dir, "passkeys.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := post(d.Unlock, d.sign(t, typeGet, challengeFrom(t, d.Challenge), newKey(t)))
	if msg, _ := out["error"].(string); code != http.StatusInternalServerError || msg == "" || strings.Contains(msg, d.dir) {
		t.Errorf("unlock with a broken key file: %d %v", code, out)
	}
}

// Removing needs a key that is there: an unknown or empty id is refused and
// ends nothing, the sessions codes opened included.
func TestRemoveRefusesAnUnknownKey(t *testing.T) {
	d := start(t.TempDir(), testCred)
	d.Enable(testPort)
	owner, other := d.open(t, true), d.open(t, false)
	if code := d.register(t, owner, newKey(t)); code != http.StatusOK {
		t.Fatalf("register: %d", code)
	}
	for _, body := range []map[string]any{{"id": ""}, {}, {"id": "bm9wZQ"}} {
		if code, out := d.call(d.Remove, owner, body); code != http.StatusNotFound {
			t.Errorf("remove %v: %d %v, want a refusal", body, code, out)
		}
		if !d.trusts(other) || !d.trusts(owner) {
			t.Errorf("remove %v ended a session", body)
		}
	}
	if _, out := d.call(d.Keys, owner, nil); len(out["keys"].([]any)) != 1 {
		t.Errorf("keys: %v", out)
	}
}

// Lock ends the caller's session and no other, takes its leave to register
// with it, and asked by nobody in particular does nothing.
func TestLockEndsOnlyTheCallersSession(t *testing.T) {
	d := start(t.TempDir(), testCred)
	d.Enable(testPort)
	mine, other := d.open(t, true), d.open(t, false)
	for _, auth := range []string{d.cred, "", mine} {
		if code, out := d.call(d.Lock, auth, nil); code != http.StatusOK {
			t.Fatalf("lock: %d %v", code, out)
		}
	}
	if d.trusts(mine) {
		t.Error("the locked session still works")
	}
	if !d.trusts(other) {
		t.Error("another session was ended")
	}
	if len(d.grants) != 0 {
		t.Error("the locked session may still register a key")
	}
}
