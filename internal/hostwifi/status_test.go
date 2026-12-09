// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package hostwifi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReadStatus_WedgedNetworksetupReturnsByDeadline(t *testing.T) {
	ports := []byte("Hardware Port: Wi-Fi\nDevice: en0\n\n")
	power := []byte("Wi-Fi Power (en0): On\n")
	network := []byte("Current Wi-Fi Network: LabNet\n")
	cases := []struct {
		name  string
		block int
		want  string
	}{
		{"list ports", 0, "networksetup -listallhardwareports:"},
		{"airport power", 1, "networksetup -getairportpower en0:"},
		{"airport network", 2, "networksetup -getairportnetwork en0:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			var calls int
			prev := networksetupCmd
			networksetupCmd = func(ctx context.Context, args ...string) ([]byte, error) {
				n := calls
				calls++
				if n == tc.block {
					<-release
					return nil, errors.New("networksetup still running")
				}
				switch args[0] {
				case "-listallhardwareports":
					return ports, nil
				case "-getairportpower":
					return power, nil
				case "-getairportnetwork":
					return network, nil
				default:
					return nil, fmt.Errorf("unexpected args %q", args)
				}
			}
			t.Cleanup(func() {
				networksetupCmd = prev
				close(release)
			})

			started := time.Now()
			got := make(chan error, 1)
			go func() {
				_, err := ReadStatus()
				got <- err
			}()
			limit := networksetupDeadline + time.Second
			select {
			case err := <-got:
				elapsed := time.Since(started)
				if elapsed+200*time.Millisecond < networksetupDeadline {
					t.Fatalf("ReadStatus returned in %v, before deadline %v", elapsed, networksetupDeadline)
				}
				if elapsed > limit {
					t.Fatalf("ReadStatus returned after %v, deadline %v", elapsed, networksetupDeadline)
				}
				if err == nil || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("ReadStatus err = %v, want deadline exceeded", err)
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("ReadStatus err = %q, want it to name %s", err, tc.want)
				}
			case <-time.After(limit):
				t.Fatalf("ReadStatus still blocked after %v; a wedged networksetup hung the status path", limit)
			}
		})
	}
}

func TestReadStatus_PromptNetworksetupUnchanged(t *testing.T) {
	prev := networksetupCmd
	t.Cleanup(func() { networksetupCmd = prev })

	cases := []struct {
		name    string
		power   string
		network string
		want    Status
	}{
		{
			name:    "on and associated",
			power:   "Wi-Fi Power (en0): On\n",
			network: "Current Wi-Fi Network: LabNet\n",
			want:    Status{Device: "en0", PowerOn: true, SSID: "LabNet", Connected: true},
		},
		{
			name:    "power off keeps association from counting",
			power:   "Wi-Fi Power (en0): Off\n",
			network: "Current Wi-Fi Network: LabNet\n",
			want:    Status{Device: "en0", PowerOn: false, SSID: "LabNet", Connected: false},
		},
		{
			name:    "on but not associated",
			power:   "Wi-Fi Power (en0): On\n",
			network: "You are not associated with an AirPort network.\n",
			want:    Status{Device: "en0", PowerOn: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			networksetupCmd = func(ctx context.Context, args ...string) ([]byte, error) {
				switch args[0] {
				case "-listallhardwareports":
					return []byte("Hardware Port: Ethernet\nDevice: en5\n\nHardware Port: Wi-Fi\nDevice: en0\n\n"), nil
				case "-getairportpower":
					if len(args) != 2 || args[1] != "en0" {
						return nil, fmt.Errorf("power args %q", args)
					}
					return []byte(tc.power), nil
				case "-getairportnetwork":
					if len(args) != 2 || args[1] != "en0" {
						return nil, fmt.Errorf("network args %q", args)
					}
					return []byte(tc.network), nil
				default:
					return nil, fmt.Errorf("unexpected args %q", args)
				}
			}
			st, err := ReadStatus()
			if err != nil {
				t.Fatal(err)
			}
			if st != tc.want {
				t.Fatalf("ReadStatus = %+v, want %+v", st, tc.want)
			}
		})
	}
}
