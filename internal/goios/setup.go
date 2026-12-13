// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package goios

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// Providers can hang even after the caller gives up. Each nested layer
// has its own quota, so a service waiting for its resolver cannot take
// the resolver's last slot. Allow a replacement for a stuck generation
// and enough capacity for sixteen devices at that load.
const (
	perDevice       = 2
	setupLimit      = 16 * perDevice
	lookupTimeout   = 3 * time.Second
	providerTimeout = 20 * time.Second
)

type setupBudget struct {
	name   string
	mu     sync.Mutex
	total  int
	active map[string]*SetupPressure
}

var (
	providerOpens  = setupBudget{name: "service"}
	resolverSetups = setupBudget{name: "resolver"}
	lookups        = setupBudget{name: "lookup"}
	census         = setupBudget{name: "attachment"}
)

// SetupPressure describes occupied slots, including abandoned calls still
// waiting for go-ios. A drained generation leaves no historical alarm.
type SetupPressure struct {
	Device   string `json:"device"`
	Stage    string `json:"stage"`
	Active   int    `json:"active"`
	Limit    int    `json:"limit"`
	Refusals int    `json:"refusals"`
}

func SetupPressures() []SetupPressure {
	var out []SetupPressure
	for _, b := range []*setupBudget{&providerOpens, &resolverSetups, &lookups, &census} {
		b.mu.Lock()
		for _, p := range b.active {
			if p.Active == perDevice || b.total == setupLimit || p.Refusals > 0 {
				out = append(out, *p)
			}
		}
		b.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b SetupPressure) int {
		if a.Device == b.Device {
			return strings.Compare(a.Stage, b.Stage)
		}
		return strings.Compare(a.Device, b.Device)
	})
	return out
}

func (b *setupBudget) acquire(id string) (func(), error) {
	key := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(id), "-", ""))
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.active[key]
	if b.total >= setupLimit || p != nil && p.Active >= perDevice {
		if p != nil {
			p.Refusals++
		}
		return nil, fmt.Errorf("%w: %s setup slots exhausted for %s", ErrResolveTimeout, b.name, id)
	}
	if p == nil {
		if b.active == nil {
			b.active = make(map[string]*SetupPressure)
		}
		p = &SetupPressure{Device: id, Stage: b.name, Limit: perDevice}
		b.active[key] = p
	}
	p.Active++
	b.total++
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.total--
		p.Active--
		if p.Active == 0 {
			delete(b.active, key)
		}
	}, nil
}

// OpenProvider bounds only reversible acquisitions. Never run a mutation
// here. Late connections are disposed of before returning their slot.
func OpenProvider[T any](ctx context.Context, r *Resolver, id string, call func() (T, error), late func(T)) (T, error) {
	return boundedSetup(ctx, &providerOpens, r, id, providerTimeout, call, late)
}

func AttachmentList[T any](ctx context.Context, id string, call func() (T, error)) (T, error) {
	return boundedSetup(ctx, &census, nil, id, lookupTimeout, call, nil)
}

func boundedSetup[T any](parent context.Context, b *setupBudget, r *Resolver, id string, limit time.Duration, call func() (T, error), late func(T)) (T, error) {
	var zero T
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	release, err := b.acquire(id)
	if err != nil {
		if r != nil {
			r.noteResolve(id, true)
		}
		return zero, err
	}
	type result struct {
		v   T
		err error
	}
	ch := make(chan result)
	go func() {
		defer release()
		if ctx.Err() != nil {
			return
		}
		v, err := call()
		select {
		case ch <- result{v, err}:
		case <-ctx.Done():
			if err == nil && late != nil {
				late(v)
			}
		}
	}()
	select {
	case res := <-ch:
		return res.v, res.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
			if r != nil {
				r.noteResolve(id, true)
			}
			return zero, fmt.Errorf("%w: %s for %s exceeded %s: %w", ErrResolveTimeout, b.name, id, limit, ctx.Err())
		}
		return zero, ctx.Err()
	}
}
