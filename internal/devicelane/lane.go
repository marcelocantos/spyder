// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package devicelane gives each device one mutex that every path which
// mutates that device's automation state has to take: reservation
// admission, an attended retry, the periodic supervisor, and USB
// tether events. The key is the reservation store's canonical name
// when one has been registered, so a tick on a UDID and an acquire of
// its alias wait on the same lock.
package devicelane

import (
	"sync"
	"sync/atomic"
)

var (
	mapMu sync.Mutex
	locks = map[string]*sync.Mutex{}
	canon atomic.Value // func(string) string
)

func init() {
	canon.Store(identity)
}

func identity(id string) string { return id }

// SetCanonical installs the function that maps a device reference to
// the lane key. The reservation store registers its normalizer so
// admission and supervision share a key. Nil restores identity.
func SetCanonical(fn func(string) string) {
	if fn == nil {
		canon.Store(identity)
		return
	}
	canon.Store(fn)
}

// Key is the lane name for id. An empty id has no lane.
func Key(id string) string {
	if id == "" {
		return ""
	}
	fn, _ := canon.Load().(func(string) string)
	if fn == nil {
		return id
	}
	if key := fn(id); key != "" {
		return key
	}
	return id
}

func lockFor(key string) *sync.Mutex {
	mapMu.Lock()
	defer mapMu.Unlock()
	l := locks[key]
	if l == nil {
		l = &sync.Mutex{}
		locks[key] = l
	}
	return l
}

// With runs fn while holding id's lane. An empty id runs fn unlocked.
// The canonical function is not called under the map lock. fn must not
// call With for the same key: the mutex is not reentrant.
func With(id string, fn func()) {
	if fn == nil {
		return
	}
	if id == "" {
		fn()
		return
	}
	l := lockFor(Key(id))
	l.Lock()
	defer l.Unlock()
	fn()
}
