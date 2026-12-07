// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/pigeon/crypto"

	"github.com/marcelocantos/spyder/internal/streamrelay"
)

// storeFixture is a state dir holding the daemon's identity and a valid
// bindings.json for two players, written by the store itself.
type storeFixture struct {
	dir      string
	localPub []byte
	peers    []string // the two bound players' instance ids
	valid    []byte   // bindings.json as the store wrote it
}

func identityAt(t *testing.T, path string) crypto.Identity {
	t.Helper()
	id, err := crypto.NewFileIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// responderRecord is the record a daemon with key localPub would store for
// a freshly generated player.
func responderRecord(t *testing.T, localPub []byte) *crypto.PairingRecord {
	t.Helper()
	peer := identityAt(t, filepath.Join(t.TempDir(), "player.json"))
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	return &crypto.PairingRecord{
		Role:              crypto.RoleResponder,
		LocalStaticPublic: localPub,
		PeerStaticPublic:  peer.PublicKey(),
		PeerInstanceID:    crypto.InstanceIDFromPublicKey(peer.PublicKey()),
		PairingSecret:     secret,
		RelayURL:          "https://relay.invalid",
	}
}

func newStoreFixture(t *testing.T) *storeFixture {
	t.Helper()
	dir := t.TempDir()
	f := &storeFixture{dir: dir, localPub: identityAt(t, IdentityPath(dir)).PublicKey()}
	s, err := loadBindingStore(BindingsPath(dir), f.localPub)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rec := responderRecord(t, f.localPub)
		if err := s.add(rec, time.Now()); err != nil {
			t.Fatal(err)
		}
		f.peers = append(f.peers, rec.PeerInstanceID)
	}
	if f.valid, err = os.ReadFile(BindingsPath(dir)); err != nil {
		t.Fatal(err)
	}
	return f
}

// edit returns the valid file with mutate applied to its decoded form.
func (f *storeFixture) edit(t *testing.T, mutate func(*storeFile)) []byte {
	t.Helper()
	var sf storeFile
	if err := json.Unmarshal(f.valid, &sf); err != nil {
		t.Fatal(err)
	}
	mutate(&sf)
	out, err := json.Marshal(sf)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func encodeRecord(t *testing.T, rec *crypto.PairingRecord) string {
	t.Helper()
	raw, err := rec.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// The control for every rejection below: the file those cases damage loads
// as written, through the store and through New.
func TestBindingsFileLoadsAsWritten(t *testing.T) {
	f := newStoreFixture(t)
	s, err := loadBindingStore(BindingsPath(f.dir), f.localPub)
	if err != nil {
		t.Fatal(err)
	}
	for _, peer := range f.peers {
		rec, ok := s.record(peer)
		if !ok || rec.PeerInstanceID != peer {
			t.Fatalf("binding %s did not load: %v %v", peer, rec, ok)
		}
	}
	b, err := New(Config{StreamRelay: streamrelay.New(), StateDir: f.dir})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if got := b.Status().Bindings; len(got) != 2 {
		t.Fatalf("backend loaded %d bindings, want 2: %+v", len(got), got)
	}
	// A re-encoded but unchanged file still loads: edit() itself does not
	// make a case fail.
	if err := os.WriteFile(BindingsPath(f.dir), f.edit(t, func(*storeFile) {}), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err = loadBindingStore(BindingsPath(f.dir), f.localPub); err != nil || len(s.list()) != 2 {
		t.Fatalf("re-encoded file: %v", err)
	}
}

func TestDamagedBindingsFileIsRejectedWhole(t *testing.T) {
	f := newStoreFixture(t)
	first, second := f.peers[0], f.peers[1]

	cases := []struct {
		name    string
		content func(t *testing.T) []byte
		syntax  bool // must be reported as a JSON syntax error
	}{
		{name: "truncated", syntax: true, content: func(*testing.T) []byte { return f.valid[:len(f.valid)-10] }},
		{name: "not json", syntax: true, content: func(*testing.T) []byte { return []byte("not json at all") }},
		{name: "empty file", syntax: true, content: func(*testing.T) []byte { return nil }},
		{name: "trailing bytes", syntax: true, content: func(*testing.T) []byte { return append(bytes.Clone(f.valid), "{}"...) }},
		{name: "newer version", content: func(t *testing.T) []byte {
			return f.edit(t, func(sf *storeFile) { sf.Version = storeVersion + 1 })
		}},
		{name: "no version", content: func(t *testing.T) []byte {
			return f.edit(t, func(sf *storeFile) { sf.Version = 0 })
		}},
		{name: "record not base64", content: func(t *testing.T) []byte {
			return f.edit(t, func(sf *storeFile) {
				sb := sf.Bindings[second]
				sb.Record = "!!! not base64 !!!"
				sf.Bindings[second] = sb
			})
		}},
		{name: "record cut short", content: func(t *testing.T) []byte {
			return f.edit(t, func(sf *storeFile) {
				sb := sf.Bindings[second]
				sb.Record = sb.Record[:len(sb.Record)/2]
				sf.Bindings[second] = sb
			})
		}},
		{name: "record filed under another player", content: func(t *testing.T) []byte {
			return f.edit(t, func(sf *storeFile) {
				sf.Bindings[first], sf.Bindings[second] = sf.Bindings[second], sf.Bindings[first]
			})
		}},
		{name: "record filed under an unbound id", content: func(t *testing.T) []byte {
			stranger := responderRecord(t, f.localPub).PeerInstanceID
			return f.edit(t, func(sf *storeFile) {
				sf.Bindings[stranger] = sf.Bindings[second]
				delete(sf.Bindings, second)
			})
		}},
		{name: "record made for another daemon", content: func(t *testing.T) []byte {
			other := identityAt(t, filepath.Join(t.TempDir(), "other-daemon.json"))
			rec := responderRecord(t, other.PublicKey())
			return f.edit(t, func(sf *storeFile) {
				sf.Bindings[rec.PeerInstanceID] = storedBinding{Record: encodeRecord(t, rec), PairedAt: time.Now()}
			})
		}},
		{name: "player-side record", content: func(t *testing.T) []byte {
			rec := responderRecord(t, f.localPub)
			rec.Role = crypto.RoleInitiator
			return f.edit(t, func(sf *storeFile) {
				sf.Bindings[rec.PeerInstanceID] = storedBinding{Record: encodeRecord(t, rec), PairedAt: time.Now()}
			})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := tc.content(t)
			path := BindingsPath(f.dir)
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}

			s, err := loadBindingStore(path, f.localPub)
			if err == nil {
				t.Fatalf("loaded a damaged bindings.json with %d bindings", len(s.list()))
			}
			if s != nil {
				t.Fatalf("a rejected file still produced a store with %d bindings", len(s.list()))
			}
			var syntax *json.SyntaxError
			if tc.syntax && !errors.As(err, &syntax) {
				t.Errorf("unparsable file reported as %q, not as a JSON syntax error", err)
			}

			// The daemon's entry point refuses too: no backend, so no player
			// in the file (damaged or not) can connect.
			b, err := New(Config{StreamRelay: streamrelay.New(), StateDir: f.dir})
			if err == nil {
				b.Close()
				t.Fatalf("New accepted a damaged bindings.json: %+v", b.Status().Bindings)
			}
			if b != nil {
				t.Fatal("New returned a backend with its error")
			}

			// Rejecting must not rewrite the evidence.
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, content) {
				t.Fatal("a rejected bindings.json was rewritten")
			}
		})
	}
}
