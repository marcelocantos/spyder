// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/standing"
)

// Hashing an APK on the phone and the build on the host is the dearest
// question a standing order asks, and an order asks it at every check
// (about every 30 s, over Wi-Fi too) for as long as the device holds a
// same-version app spyder cannot certify. Each answer is therefore kept
// until something it depended on changes.
const (
	// apkErrorRetry is the first wait after a failed attempt; each
	// further failure on the same reading doubles it, up to
	// apkErrorRetryMax.
	apkErrorRetry    = time.Minute
	apkErrorRetryMax = 16 * time.Minute
	// apkUnreadableRetry is how long "split or unreadable" stands before
	// it is asked again: a read that failed once may be a passing fault.
	apkUnreadableRetry = time.Hour
	// apkShortRetry bounds a verdict that must not stand long: a match
	// (it is acted on at once), and anything read from an install the
	// device cannot tell apart from another (no install path, or no
	// install time, so a same-second replacement would share its key).
	apkShortRetry = 2 * time.Minute
)

// apkKey is everything a verdict depends on. A reinstall of the app moves
// updated (and may move version); a new build moves fingerprint.
type apkKey struct {
	device, bundle, version, path, fingerprint string
	updated                                    int64
}

// apkVerdict is one remembered answer.
type apkVerdict struct {
	installed standing.Installed
	matched   bool
	unproven  string
	err       error
	// retryAfter, when non-zero, is how long the answer stands; zero
	// stands while the key does. failures counts failed attempts in a row
	// on this key.
	retryAfter time.Duration
	failures   int
	until      time.Time
}

type apkMemoEntry struct {
	key apkKey
	v   apkVerdict
}

// apkMemo keeps the latest verdict per device and app, and the host
// digest of the latest build. The zero value works.
type apkMemo struct {
	mu      sync.Mutex
	now     func() time.Time // tests
	entries map[[2]string]apkMemoEntry
	host    struct{ fingerprint, sum string }
}

func (m *apkMemo) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// get returns the verdict for key if it still stands.
func (m *apkMemo) get(key apkKey) (apkVerdict, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[[2]string{key.device, key.bundle}]
	if !ok || e.key != key || !m.clock().Before(e.v.until) {
		return apkVerdict{}, false
	}
	return e.v, true
}

// put records a verdict, setting how long it stands. A failure backs off
// further each time it repeats on the same reading.
func (m *apkMemo) put(key apkKey, v apkVerdict) {
	m.mu.Lock()
	defer m.mu.Unlock()
	slot := [2]string{key.device, key.bundle}
	if m.entries == nil {
		m.entries = map[[2]string]apkMemoEntry{}
	}
	now := m.clock()
	switch {
	case v.err != nil:
		if prev, ok := m.entries[slot]; ok && prev.key == key {
			v.failures = prev.v.failures
		}
		v.failures++
		wait := apkErrorRetry << min(v.failures-1, 4)
		v.until = now.Add(min(wait, apkErrorRetryMax))
	case key.path == "" || key.updated == 0 || v.matched:
		v.until = now.Add(apkShortRetry)
	case v.retryAfter > 0:
		v.until = now.Add(v.retryAfter)
	default:
		v.until = now.Add(100 * 365 * 24 * time.Hour)
	}
	m.entries[slot] = apkMemoEntry{key, v}
}

// hostDigest hashes the build's APK, once per fingerprint. A build that
// changed while it was read is errBuildMoving and is not remembered.
func (m *apkMemo) hostDigest(ctx context.Context, b standing.Build) (string, error) {
	m.mu.Lock()
	if m.host.fingerprint == b.Fingerprint {
		sum := m.host.sum
		m.mu.Unlock()
		return sum, nil
	}
	m.mu.Unlock()
	file, err := os.Open(b.Path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	if _, err = io.Copy(h, file); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	after, err := identifyBuild(b.Path, nil)
	if err != nil || after.Fingerprint != b.Fingerprint {
		return "", errBuildMoving
	}
	sum := hex.EncodeToString(h.Sum(nil))
	m.mu.Lock()
	m.host.fingerprint, m.host.sum = b.Fingerprint, sum
	m.mu.Unlock()
	return sum, nil
}
