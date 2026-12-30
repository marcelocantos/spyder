// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package hostwifi

import (
	"context"
	"slices"
	"testing"
)

// A caller that goes away once Wi-Fi is off must not leave it off.
func TestBounceTurnsWiFiBackOnWhenTheCallerGoes(t *testing.T) {
	oldPower, oldDelay := networksetupPower, bounceSettleDelay
	t.Cleanup(func() { networksetupPower, bounceSettleDelay = oldPower, oldDelay })
	bounceSettleDelay = 0
	ctx, cancel := context.WithCancel(context.Background())
	var sent []string
	networksetupPower = func(step context.Context, _, power string) error {
		if step.Err() != nil {
			return step.Err()
		}
		sent = append(sent, power)
		cancel()
		return nil
	}
	if err := Bounce(ctx, "en0"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent, []string{"off", "on"}) {
		t.Fatalf("sent %q", sent)
	}
}
