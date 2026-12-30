// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"regexp"
	"strings"
	"sync"

	"github.com/marcelocantos/spyder/internal/sever"
)

// BounceFake is the bounce's side of a test's fake device, for tests of
// the layers above this package: it acknowledges a launch and afterwards
// shows the journal of a bounce that ran. The script's own behaviour is
// tested here, against a shell.
type BounceFake struct {
	mu       sync.Mutex
	nonce    string
	launches int
}

var bounceFakeNonce = regexp.MustCompile(`^n='([a-z0-9]+)'\nroot='[^'\n]*/spyder-sever-wifi-bounce'\n`)

// Launch answers cmd when it is a bounce's launch.
func (b *BounceFake) Launch(cmd string) ([]byte, bool) {
	m := bounceFakeNonce.FindStringSubmatch(cmd)
	if m == nil {
		return nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nonce = m[1]
	b.launches++
	return []byte("spyder-ack " + b.nonce + " 1798600000\n"), true
}

// Journal is what precedes the Wi-Fi status in the answer to cmd: the
// journal and the mark after it when cmd reads a bounce's journal, and
// nothing otherwise.
func (b *BounceFake) Journal(cmd string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	// A run's journal is its own: the read names the run it is of.
	if !strings.HasPrefix(cmd, "cat "+sever.DeviceDir+"/spyder-sever-"+WiFiBounce.Name+"/run-") {
		return ""
	}
	if b.nonce == "" || !strings.HasPrefix(cmd, sever.JournalCmd(sever.DeviceDir, WiFiBounce.Name, b.nonce)) {
		return "\nspyder-wifi\n"
	}
	return "armed " + b.nonce + "\nadbwifi 0\nstarted 1798600001\noff 1798600002\non 1798600005\ndone\n\nspyder-wifi\n"
}

// Launches counts the bounces launched.
func (b *BounceFake) Launches() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.launches
}
