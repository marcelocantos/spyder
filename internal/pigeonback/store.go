// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/marcelocantos/pigeon/crypto"
)

// storeVersion is the on-disk schema of bindings.json.
const storeVersion = 1

// Binding is one player bound to this daemon: the pigeon v2 pairing record
// (the peer's static key and the pairing secret; no private key) plus when
// it was made.
type Binding struct {
	PeerID   string
	PairedAt time.Time
	Record   *crypto.PairingRecord
}

// BindingInfo is a Binding without its secret, for listings.
type BindingInfo struct {
	PeerID   string    `json:"peer_id"`
	PairedAt time.Time `json:"paired_at"`
}

type storedBinding struct {
	Record   string    `json:"record"` // base64url-nopad of PairingRecord.Marshal
	PairedAt time.Time `json:"paired_at"`
}

type storeFile struct {
	Version  int                      `json:"version"`
	Bindings map[string]storedBinding `json:"bindings"`
}

// bindingStore persists pairing records under the state dir. Keys are the
// instance IDs computed from each player's authenticated static key.
type bindingStore struct {
	path     string
	localPub []byte

	mu       sync.RWMutex
	bindings map[string]Binding
}

func loadBindingStore(path string, localPub []byte) (*bindingStore, error) {
	s := &bindingStore{path: path, localPub: localPub, bindings: map[string]Binding{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f storeFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if f.Version != storeVersion {
		return nil, fmt.Errorf("%s: unsupported version %d", path, f.Version)
	}
	for id, sb := range f.Bindings {
		raw, err := base64.RawURLEncoding.DecodeString(sb.Record)
		if err != nil {
			return nil, fmt.Errorf("binding %s: %w", id, err)
		}
		rec, err := crypto.UnmarshalPairingRecord(raw, localPub)
		if err != nil {
			return nil, fmt.Errorf("binding %s: %w", id, err)
		}
		if rec.PeerInstanceID != id || rec.Role != crypto.RoleResponder {
			return nil, fmt.Errorf("binding %s: record is for peer %s", id, rec.PeerInstanceID)
		}
		s.bindings[id] = Binding{PeerID: id, PairedAt: sb.PairedAt, Record: rec}
	}
	return s, nil
}

// record returns the pairing record for peer, if bound.
func (s *bindingStore) record(peer string) (*crypto.PairingRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.bindings[peer]
	return b.Record, ok
}

func (s *bindingStore) has(peer string) bool {
	_, ok := s.record(peer)
	return ok
}

func (s *bindingStore) list() []BindingInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]BindingInfo, 0, len(s.bindings))
	for id, b := range s.bindings {
		out = append(out, BindingInfo{PeerID: id, PairedAt: b.PairedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PairedAt.Before(out[j].PairedAt) })
	return out
}

// add binds rec's peer (replacing an earlier binding of the same player)
// and persists the store.
func (s *bindingStore) add(rec *crypto.PairingRecord, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, had := s.bindings[rec.PeerInstanceID]
	s.bindings[rec.PeerInstanceID] = Binding{PeerID: rec.PeerInstanceID, PairedAt: now, Record: rec}
	if err := s.saveLocked(); err != nil {
		if had {
			s.bindings[rec.PeerInstanceID] = prev
		} else {
			delete(s.bindings, rec.PeerInstanceID)
		}
		return err
	}
	return nil
}

// remove unbinds peer. It reports whether peer was bound.
func (s *bindingStore) remove(peer string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.bindings[peer]
	if !ok {
		return false, nil
	}
	delete(s.bindings, peer)
	if err := s.saveLocked(); err != nil {
		s.bindings[peer] = prev
		return true, err
	}
	return true, nil
}

// saveLocked writes the store atomically, 0600 (it holds pairing secrets).
func (s *bindingStore) saveLocked() error {
	f := storeFile{Version: storeVersion, Bindings: map[string]storedBinding{}}
	for id, b := range s.bindings {
		raw, err := b.Record.Marshal()
		if err != nil {
			return fmt.Errorf("binding %s: %w", id, err)
		}
		f.Bindings[id] = storedBinding{Record: base64.RawURLEncoding.EncodeToString(raw), PairedAt: b.PairedAt}
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".bindings-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}
