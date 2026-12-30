// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// `adb emu kill` is sent over the connection it ends, so the emulator's
// shutdown is judged by whether adb still lists it and not by the reply.
func TestShutdownEmulatorLooksForTheEmulator(t *testing.T) {
	const id = "emulator-6458"
	oldGone, oldEvery := emulatorGone, emulatorGoneEvery
	emulatorGone, emulatorGoneEvery = 200*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { emulatorGone, emulatorGoneEvery = oldGone, oldEvery })

	for _, c := range []struct {
		name    string
		killErr error // what adb says of the kill
		stops   bool  // whether the emulator leaves adb's list
		wantErr string
	}{
		{"accepted and gone", nil, true, ""},
		{"reply lost and gone", errors.New("error: closed"), true, ""},
		{"accepted and still up", nil, false, "still listed"},
		{"refused and still up", errors.New("error: could not connect to TCP port 6458"), false, "could not connect"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var killed bool
			restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
				switch strings.Join(args, " ") {
				case "-s " + id + " emu kill":
					killed = true
					if c.killErr != nil {
						return nil, []byte(c.killErr.Error()), c.killErr
					}
					return []byte("OK: killing emulator, bye bye\n"), nil, nil
				case "devices -l":
					out := "List of devices attached\nemulator-6460 device product:sdk transport_id:9\n"
					if !killed || !c.stops {
						out += id + " device product:sdk transport_id:7\n"
					}
					return []byte(out), nil, nil
				}
				return nil, nil, nil
			})
			defer restore()
			err := ShutdownEmulator(WithInteractive(t.Context()), id)
			if c.wantErr == "" && err != nil {
				t.Fatalf("an emulator that stopped: %v", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("an emulator that stayed up: %v", err)
			}
		})
	}
}
