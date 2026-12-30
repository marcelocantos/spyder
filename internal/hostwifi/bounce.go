// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package hostwifi

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

var bounceSettleDelay = 2 * time.Second

const powerTimeout = 10 * time.Second

// networksetupPower is replaceable in tests.
var networksetupPower = func(ctx context.Context, device, power string) error {
	out, err := exec.CommandContext(ctx, "networksetup", "-setairportpower", device, power).CombinedOutput()
	if err != nil {
		return fmt.Errorf("networksetup -setairportpower %s %s: %w: %s", device, power, err, string(out))
	}
	return nil
}

// Bounce turns the Wi-Fi hardware port off and back on via networksetup.
// Once "off" has been asked for, "on" is always asked for, whatever happens
// to the caller or to "off": the caller may have been reaching us over the
// Wi-Fi it just cut.
func Bounce(ctx context.Context, device string) error {
	if device == "" {
		st, err := ReadStatus()
		if err != nil {
			return err
		}
		device = st.Device
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	var errs []error
	for _, power := range []string{"off", "on"} {
		step, cancel := context.WithTimeout(ctx, powerTimeout)
		errs = append(errs, networksetupPower(step, device, power))
		cancel()
		time.Sleep(bounceSettleDelay)
	}
	return errors.Join(errs...)
}
