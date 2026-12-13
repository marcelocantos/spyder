// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	goios_ios "github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/afc"
	"github.com/danielpaulus/go-ios/ios/house_arrest"
)

// iOS has no audio service a host can read, so the app's own BusyFile,
// in its Documents directory, is the only signal. house_arrest reaches an
// app's container when the app is development-signed (the owner's own
// builds); for any other app, or one that keeps no BusyFile, the answer
// is AudioUnknown. iOS cannot name the writer's process either, so a busy
// claim is believed only while the app keeps rewriting it (BusyHeartbeat):
// an app that is suspended or killed stops writing, and a suspended app
// is not recording or playing.

// busyFileMaxBytes bounds the read of a BusyFile.
const busyFileMaxBytes = 4096

// AudioInUse says, for each package, whether it is recording or playing,
// from its BusyFile.
func (a *IOSAdapter) AudioInUse(ctx context.Context, id string, packages []string) ([]AudioUse, error) {
	if a == nil || a.goios == nil {
		return nil, errors.New("ios session is not configured")
	}
	type result struct {
		uses []AudioUse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		uses, err := a.audioInUse(id, packages)
		done <- result{uses, err}
	}()
	select {
	case r := <-done:
		return r.uses, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *IOSAdapter) audioInUse(id string, packages []string) ([]AudioUse, error) {
	dev, err := a.goios.Session(id)
	if err != nil {
		return nil, err
	}
	values, err := goios_ios.GetValues(dev)
	if err != nil {
		return nil, fmt.Errorf("reading the device's clock: %w", err)
	}
	now := time.UnixMilli(int64(values.Value.TimeIntervalSince1970 * 1000))
	uses := make([]AudioUse, len(packages))
	for i, pkg := range packages {
		text, err := readIOSBusyFile(dev, pkg)
		uses[i] = iosBusyVerdict(pkg, text, err, now)
	}
	return uses, nil
}

// errNotInstalled is readIOSBusyFile's answer for an app the device does
// not have.
var errNotInstalled = errors.New("not installed")

func readIOSBusyFile(dev goios_ios.DeviceEntry, pkg string) (string, error) {
	c, err := house_arrest.New(dev, pkg)
	if err != nil {
		if strings.Contains(err.Error(), "ApplicationLookupFailed") {
			return "", errNotInstalled
		}
		return "", fmt.Errorf("cannot open its container (only a development build's can be read): %w", err)
	}
	defer c.Close()
	f, err := c.Open("Documents/"+BusyFile, afc.READ_ONLY)
	if err != nil {
		return "", nil // no BusyFile: it publishes nothing
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, busyFileMaxBytes))
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", BusyFile, err)
	}
	return string(b), nil
}

// iosBusyVerdict is the answer for one app from its BusyFile's text, the
// error reading it, and the device's clock.
func iosBusyVerdict(pkg, text string, readErr error, now time.Time) AudioUse {
	u := AudioUse{Package: pkg, Source: AudioFromApp}
	if errors.Is(readErr, errNotInstalled) {
		u.Kind, u.Detail = AudioSilent, pkg+" is not installed"
		return u
	}
	if readErr != nil {
		u.Kind, u.Detail = AudioUnknown, readErr.Error()
		return u
	}
	c := parseBusyFile(text)
	switch {
	case !c.published:
		u.Kind, u.Detail = AudioUnknown, "it keeps no "+BusyFile+", and iOS has no other signal"
	case c.err != "":
		u.Kind, u.Detail = AudioUnknown, c.err
	case c.state == "idle":
		u.Kind, u.Detail = AudioSilent, BusyFile+" says idle"
	case c.at.IsZero():
		u.Kind, u.Detail = AudioUnknown, BusyFile+" says "+c.state+" but not when"
	case now.Sub(c.at) > busyStale:
		u.Kind, u.Detail = AudioSilent, fmt.Sprintf("%s said %s %s ago and has not been rewritten since", BusyFile, c.state, now.Sub(c.at).Round(time.Second))
	default:
		u.Kind, u.Detail = c.state, BusyFile+" says "+c.state
	}
	return u
}
