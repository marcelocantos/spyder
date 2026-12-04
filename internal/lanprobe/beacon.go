// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"
)

// beaconPrefix starts every beacon datagram.
const beaconPrefix = "spyder-lan "

// Beacon is the UDP listener devices send their beacons to. It records
// which tokens arrived and never replies.
type Beacon struct {
	conn *net.UDPConn

	mu      sync.Mutex
	arrived map[string]time.Time
	waiters map[string]chan struct{}
}

// ListenBeacon opens the beacon listener on an ephemeral UDP port on
// every interface.
func ListenBeacon() (*Beacon, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	b := &Beacon{conn: conn, arrived: map[string]time.Time{}, waiters: map[string]chan struct{}{}}
	go b.serve()
	return b, nil
}

// Port is the listener's UDP port.
func (b *Beacon) Port() int { return b.conn.LocalAddr().(*net.UDPAddr).Port }

// Close stops the listener.
func (b *Beacon) Close() error { return b.conn.Close() }

func (b *Beacon) serve() {
	buf := make([]byte, 512)
	for {
		n, _, err := b.conn.ReadFromUDP(buf)
		if err != nil {
			if !strings.Contains(err.Error(), "use of closed") {
				slog.Warn("lanprobe: beacon listener stopped", "error", err)
			}
			return
		}
		msg := strings.TrimSpace(string(buf[:n]))
		// One datagram may carry several lines if the sender batched them.
		for line := range strings.SplitSeq(msg, "\n") {
			token, ok := strings.CutPrefix(strings.TrimSpace(line), beaconPrefix)
			if !ok || token == "" {
				continue
			}
			b.mu.Lock()
			if _, seen := b.arrived[token]; !seen {
				b.arrived[token] = time.Now()
				if w := b.waiters[token]; w != nil {
					close(w)
					delete(b.waiters, token)
				}
			}
			b.mu.Unlock()
		}
	}
}

// Expect registers a fresh token and returns it with a channel that
// closes when its beacon arrives. Call Forget when done with it.
func (b *Beacon) Expect() (string, <-chan struct{}) {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	ch := make(chan struct{})
	b.mu.Lock()
	b.waiters[token] = ch
	b.mu.Unlock()
	return token, ch
}

// Forget drops a token's bookkeeping.
func (b *Beacon) Forget(token string) {
	b.mu.Lock()
	delete(b.waiters, token)
	delete(b.arrived, token)
	b.mu.Unlock()
}

// Payload is the line a device sends for token.
func Payload(token string) string { return beaconPrefix + token }
