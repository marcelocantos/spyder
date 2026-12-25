// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/marcelocantos/spyder/internal/paths"
)

// Proving spyder to the app. The app channel is a plain TCP connection to an
// address, and a dev build dials its baked one from whatever network the
// phone is on: with the tailnet down, a hostile resolver can answer for the
// name. So a dev build carries this Mac's public key (`spyder
// app-channel-key`, baked beside the dial-in address), its hello carries a
// nonce, and spyder's ack signs that nonce, the app's bundle id and the role
// this connection plays. ge serves a peer that cannot do this nothing: no
// microphone, no input, no screenshot, no state (ge src/peer_proof.h).
//
// The private key stays in ~/.spyder. What a build carries is public, so a
// build that is copied, or read by another app on the phone, gives nothing
// away.

// Roles spyder signs. The app holds each connection to its own: a proof got
// from a launch listener (which may be on a LAN, with no peer check) says
// "launch", and is worth nothing on an app's standing dial-in.
const (
	RoleDialInTailnet = "dial-in:tailnet"
	RoleDialInLocal   = "dial-in:local"
	RoleLaunch        = "launch"
)

// PeerProof is spyder's half of the handshake, in the HelloAck.
type PeerProof struct {
	Role string `msgpack:"role"`
	Sig  string `msgpack:"sig"` // Ed25519 over peerStatement, hex
}

// noncePattern is the only nonce spyder signs: 32 bytes of hex. Fixed in
// length, so a bundle id with a line break in it cannot shift the fields of
// the statement.
var noncePattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// peerStatement is the exact text signed; ge's peer::statement builds the
// same.
func peerStatement(role, bundleID, nonce string) []byte {
	return []byte("spyder app-channel peer v1\n" + role + "\n" + bundleID + "\n" + nonce + "\n")
}

// PeerKeyPath is the private key's file (~/.spyder/app-channel-key).
func PeerKeyPath() string { return filepath.Join(paths.Base(), "app-channel-key") }

// EnsurePeerKey returns the key at path, creating it when there is no file.
// A file that is there and is not a key only its owner can read is an error,
// never replaced: every installed dev build trusts the key it was built
// with, so a new one must be somebody's decision.
func EnsurePeerKey(path string) (ed25519.PrivateKey, error) {
	key, err := readPeerKey(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("app channel key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("app channel key: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".app-channel-key-*") // 0600
	if err != nil {
		return nil, fmt.Errorf("app channel key: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.WriteString(hex.EncodeToString(seed) + "\n")
	if err := errors.Join(werr, tmp.Sync(), tmp.Close()); err != nil {
		return nil, fmt.Errorf("app channel key: %w", err)
	}
	// Link, not rename: a build and the daemon may both be first, and the
	// one that loses must use the winner's key, not replace it.
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("app channel key: %w", err)
	}
	return readPeerKey(path)
}

func readPeerKey(path string) (ed25519.PrivateKey, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("%s: want a regular file with mode 0600, found %v", path, fi.Mode())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New(path + ": not a spyder app channel key")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// PublicPeerKey is what a build bakes in.
func PublicPeerKey(key ed25519.PrivateKey) string {
	return hex.EncodeToString(key.Public().(ed25519.PublicKey))
}

// PeerKeySource yields the key to sign with. It is asked at every handshake,
// so a key made after the daemon started is used.
type PeerKeySource func() (ed25519.PrivateKey, error)

// SetPeerKey makes sessions accepted after this call prove this Mac to the
// app. Without one, no ack carries a proof.
func (m *Manager) SetPeerKey(src PeerKeySource) {
	m.mu.Lock()
	m.peerKey = src
	m.mu.Unlock()
}

func (m *Manager) peerKeyHook() PeerKeySource {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peerKey
}

func (s *Session) role() string {
	switch {
	case !s.DialIn:
		return RoleLaunch
	case strings.HasPrefix(s.Peer, DialInTailnetPrefix):
		return RoleDialInTailnet
	default:
		return RoleDialInLocal
	}
}

// proof answers the hello's nonce, or nil: an app that asked for none, or a
// spyder that cannot sign, which the app then serves nothing.
func (s *Session) proof(h *Hello) *PeerProof {
	if s.peerKey == nil || h.Nonce == "" {
		return nil
	}
	if !noncePattern.MatchString(h.Nonce) {
		slog.Warn("appchannel: hello nonce is not 32 bytes of hex; not signed", "session_id", s.ID)
		return nil
	}
	key, err := s.peerKey()
	if err != nil {
		slog.Error("appchannel: cannot prove this Mac to the app, which will refuse everything", "session_id", s.ID, "error", err)
		return nil
	}
	role := s.role()
	return &PeerProof{Role: role, Sig: hex.EncodeToString(ed25519.Sign(key, peerStatement(role, h.BundleID, h.Nonce)))}
}
