// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package battery

import (
	"context"
	"log/slog"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/telemetry"
)

// SamplerArgs constructs a Sampler. Interval and Retention default to
// DefaultInterval / DefaultRetention when zero. Now defaults to time.Now.
type SamplerArgs struct {
	Store     *Store
	List      func() ([]device.Info, error)
	State     func(id string) (device.State, error)
	Interval  time.Duration
	Retention time.Duration
	Now       func() time.Time
	// AfterTick, when set, sees each tick's samples after they are
	// stored (🎯T194.3 drain policy).
	AfterTick func(now time.Time, samples []Sample)
	// Link, when set, says how a device is attached right now (🎯T347),
	// from the link recorder's live view. It fills the sample's transport
	// and, where the sample has none, its USB speed and port.
	Link func(deviceID string) (telemetry.Link, bool)
}

// Sampler periodically Collects connected-device battery and appends
// to a Store.
type Sampler struct {
	store     *Store
	list      func() ([]device.Info, error)
	state     func(id string) (device.State, error)
	interval  time.Duration
	retention time.Duration
	now       func() time.Time
	afterTick func(now time.Time, samples []Sample)
	link      func(deviceID string) (telemetry.Link, bool)
}

// NewSampler returns a sampler. Store, List, and State must be set.
func NewSampler(args SamplerArgs) *Sampler {
	interval := args.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	retention := args.Retention
	if retention <= 0 {
		retention = DefaultRetention
	}
	now := args.Now
	if now == nil {
		now = time.Now
	}
	return &Sampler{
		store:     args.Store,
		list:      args.List,
		state:     args.State,
		interval:  interval,
		retention: retention,
		now:       now,
		afterTick: args.AfterTick,
		link:      args.Link,
	}
}

// Tick lists connected devices, appends Collect results, and prunes.
// Device reads cannot be interrupted, but once ctx is cancelled Tick
// starts no further read and writes nothing: a tick still blocked on a
// device when the daemon shuts down must not create files in the
// directory after its owner has gone (🎯T261).
func (s *Sampler) Tick(ctx context.Context) error {
	if s == nil || s.store == nil || s.list == nil || s.state == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := s.now()
	infos, err := s.list()
	if err != nil {
		return err
	}
	samples := Collect(now, infos, func(id string) (device.State, error) {
		if err := ctx.Err(); err != nil {
			return device.State{}, err
		}
		return s.state(id)
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	for i := range samples {
		sm := &samples[i]
		if s.link != nil {
			if l, ok := s.link(sm.DeviceID); ok && l.Attached() {
				sm.Transport = l.Transport
				if sm.USBSpeed == "" && l.HasUSB() {
					sm.USBSpeed, sm.USBPort = l.USBSpeed, l.USBPort
				}
			}
		}
		if err := s.store.Append(*sm); err != nil {
			slog.Warn("battery: append failed", "device", sm.DeviceID, "error", err)
		}
	}
	if s.afterTick != nil {
		s.afterTick(now, samples)
	}
	if err := s.store.Prune(now, s.retention); err != nil {
		slog.Warn("battery: prune failed", "error", err)
	}
	return nil
}

// Run ticks immediately, then on Interval until ctx is cancelled.
func (s *Sampler) Run(ctx context.Context) {
	if s == nil {
		return
	}
	if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("battery: initial tick failed", "error", err)
	}
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("battery: tick failed", "error", err)
			}
		}
	}
}
