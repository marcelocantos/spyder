// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/paths"
)

// Keep the secret separate from inventory entries, which are returned by
// resolve. Neither serials nor device-supplied values enter shell commands.
func keyPath(id string) string {
	return filepath.Join(paths.Base(), "wireless", fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
}

func marker(key string) string {
	return fmt.Sprintf("/data/local/tmp/.spyder-%x", sha256.Sum256([]byte(key)))
}

func loadKey(id string) (string, error) {
	b, err := os.ReadFile(keyPath(id))
	if err != nil {
		return "", err
	}
	// rand.Text encodes at least 128 bits in unpadded base32.
	const minKeyChars = (128 + 4) / 5
	if len(b) < minKeyChars {
		return "", errors.New("invalid wireless identity file")
	}
	return string(b), nil
}

// A fresh challenge prevents replay of a captured response. Only a hash
// leaves the device. adb pairing and a trusted USB enrollment are required.
func prove(ctx context.Context, adb string, t Transport, key string) bool {
	challenge := rand.Text()
	script := fmt.Sprintf("{ printf %%s %s; cat %s || exit 1; } | sha256sum", challenge, marker(key))
	out, err := run(ctx, adb, append(t.Selector(), "shell", script)...)
	digest, _, _ := strings.Cut(out, " ")
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(challenge+key)))
	return err == nil && subtle.ConstantTimeCompare([]byte(digest), []byte(want)) == 1
}

// EnrollUSB seeds an authorized physical USB attachment only. Use -s
// throughout so even a server restart cannot redirect the write to a
// network transport that inherited the same transport number. The return
// value is the device path, for cleanup of ephemeral lab enrollments.
func EnrollUSB(ctx context.Context, adb string, inv *inventory.Store, t Transport) (string, error) {
	if !t.USB || !t.Online || !known(inv, t.Name) {
		return "", errors.New("requires inventory USB device")
	}
	id, err := run(ctx, adb, "-s", t.Name, "shell", "getprop", "ro.serialno")
	if err != nil || id != t.Name {
		return "", errors.New("USB hardware serial mismatch")
	}
	key, err := loadKey(id)
	if errors.Is(err, os.ErrNotExist) {
		path := keyPath(id)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "", err
		}
		key = rand.Text()
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(key)
		if err = errors.Join(err, f.Close()); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	// No secret in argv or log output. Do not follow a pre-existing file.
	ctx, cancel := context.WithTimeout(ctx, commandTimeout())
	defer cancel()
	path := marker(key)
	cmd := exec.CommandContext(ctx, adb, "-s", id, "shell", "umask 077; set -C; test -f "+path+" || cat > "+path)
	cmd.Stdin = strings.NewReader(key)
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return path, fmt.Errorf("seed wireless identity: %w", err)
	}
	if !prove(ctx, adb, t, key) {
		return path, errors.New("USB identity verification failed")
	}
	return path, nil
}

// Enroll once per USB attachment. Retry after a transient failure or
// reconnect, including when Android has cleaned /data/local/tmp.
func enrollAttached(ctx context.Context, adb string, inv *inventory.Store, previous map[Transport]bool) map[Transport]bool {
	raw, err := run(ctx, adb, "devices", "-l")
	if err != nil {
		return nil
	}
	enrolled := map[Transport]bool{}
	attached := map[string]bool{}
	for _, t := range ParseTransports(raw) {
		if !t.USB || !known(inv, t.Name) {
			continue
		}
		// A device that appears on USB, online or not, is the owner
		// plugging it in: resume reconnects the governor stopped
		// (🎯T336). One that stays on the cable, even through an
		// offline poll or a new transport id, does not reset them.
		if !attached[t.Name] && !usbAttached[t.Name] {
			reconnects.reset(t.Name)
		}
		attached[t.Name] = true
		if !t.Online {
			continue
		}
		if !previous[t] {
			if _, err := EnrollUSB(ctx, adb, inv, t); err != nil {
				slog.Warn("adb: wireless enrollment failed", "device", t.Name, "error", err)
				continue
			}
			slog.Info("adb: enrolled USB device for wireless debugging", "device", t.Name)
		}
		enrolled[t] = true
	}
	usbAttached = attached
	return enrolled
}

// usbAttached is the set of serials on USB in the last enrolment round,
// so a plug-in is noticed once whether or not its enrolment succeeds.
var usbAttached = map[string]bool{}
