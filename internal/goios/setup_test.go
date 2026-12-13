// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package goios

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios"
)

// Keep real provider workers occupied after their callers have left.
// The lab variant runs this same exercise with a second physical phone.
func stallDevice(t *testing.T, r *Resolver, id string) {
	t.Helper()
	release := make(chan struct{})
	entered := make(chan struct{}, perDevice)
	drained := make(chan struct{}, perDevice)
	real := r.resolveFn
	r.resolveFn = func(udid string) (ios.DeviceEntry, int, error) {
		if udid != id {
			return real(udid)
		}
		entered <- struct{}{}
		<-release
		return ios.DeviceEntry{}, 0, errors.New("fixture released")
	}
	started := 0
	t.Cleanup(func() {
		close(release)
		for range started {
			<-drained
		}
	})
	for range perDevice {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := OpenProvider(ctx, r, id, func() (ios.DeviceEntry, error) {
				defer func() { drained <- struct{}{} }()
				dev, _, err := r.resolveWithTimeoutContext(ctx, id)
				return dev, err
			}, nil)
			done <- err
		}()
		select {
		case <-entered:
			started++
		case err := <-done:
			cancel()
			t.Fatalf("provider never entered: %v", err)
		case <-time.After(time.Second):
			cancel()
			t.Fatal("provider never entered")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned provider: %v", err)
		}
	}
	_, err := OpenProvider(context.Background(), r, id, func() (int, error) { return 1, nil }, nil)
	if !errors.Is(err, ErrResolveTimeout) {
		t.Fatalf("saturated service admitted more work: %v", err)
	}

	if _, _, err := r.resolveWithTimeoutContext(t.Context(), id); !errors.Is(err, ErrResolveTimeout) {
		t.Fatalf("resolver admitted more work: %v", err)
	}
	r.mu.Lock()
	n := r.timeouts[id]
	r.mu.Unlock()
	if n != 2 {
		t.Fatalf("service and resolver exhaustion counted %d times", n)
	}
}
func TestDeviceSetupIsolationAndRecovery(t *testing.T) {
	r := New("", 0)
	r.resolveFn = func(id string) (ios.DeviceEntry, int, error) { return ios.DeviceEntry{}, 17, nil }
	recovered := make(chan string, 1)
	r.reestablishFn = func(id string) error { recovered <- id; return nil }
	r.hostWedged = func() bool { return false }
	stallDevice(t, r, "stuck-1")
	for _, stage := range []string{"service", "resolver"} {
		found := false
		for _, p := range SetupPressures() {
			if p.Device == "stuck-1" && p.Stage == stage && p.Active == 2 && p.Refusals == 1 {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s not reported: %+v", stage, SetupPressures())
		}
	}
	if _, err := OpenProvider(t.Context(), nil, "STUCK1", func() (int, error) { return 1, nil }, nil); !errors.Is(err, ErrResolveTimeout) {
		t.Fatal("spelling bypassed quota")
	}
	if _, err := OpenProvider(t.Context(), r, "healthy", func() (ios.DeviceEntry, error) { return r.Session("healthy") }, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Session("stuck-1"); !errors.Is(err, ErrResolveTimeout) {
		t.Fatal(err)
	}
	select {
	case got := <-recovered:
		if got != "stuck-1" {
			t.Fatalf("recovered %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("repeated exhaustion did not trigger recovery")
	}
}
func TestSetupHasGlobalBackstop(t *testing.T) {
	b := setupBudget{name: "test"}
	for i := range setupLimit {
		release, err := b.acquire(fmt.Sprint(i))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	if _, err := b.acquire("new"); !errors.Is(err, ErrResolveTimeout) {
		t.Fatalf("unbounded global admission: %v", err)
	}
}
func TestLookupDeadlines(t *testing.T) {
	for _, stage := range []string{"getValues", "enrich"} {
		t.Run(stage, func(t *testing.T) {
			r := New("", 0)
			const id = "lookup"
			fakeResolveDeps(t, r, func() (ios.RsdHandshakeResponse, error) { return ios.RsdHandshakeResponse{Udid: id}, nil })
			release := make(chan struct{})
			defer close(release)
			if stage == "getValues" {
				getValuesFn = func(ios.DeviceEntry) (ios.GetAllValuesResponse, error) {
					<-release
					return ios.GetAllValuesResponse{}, nil
				}
			} else {
				enrichFn = func(string, string, ios.RsdHandshakeResponse) (ios.DeviceEntry, error) {
					<-release
					return ios.DeviceEntry{}, nil
				}
			}
			start := time.Now()
			_, err := r.Session(id)
			if !errors.Is(err, ErrResolveTimeout) || time.Since(start) > lookupTimeout+2*time.Second {
				t.Fatalf("lookup did not stop by its own deadline: %v after %s", err, time.Since(start))
			}
		})
	}
}
