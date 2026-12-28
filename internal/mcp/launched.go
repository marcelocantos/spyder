// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// launchRegistry remembers which processes spyder started on which
// device, so the idle policy can stop them when nobody is using the
// device (🎯T194.2). It is saved to disk so a daemon restart does not
// forget a game left running. A process spyder did not start is never
// spyder's to stop.
type launchRegistry struct {
	mu   sync.Mutex
	path string // "" keeps it in memory (tests)
	// apps maps device id → bundle id → entry.
	apps map[string]map[string]launchEntry
	// kept is why each app was last left running, so the reason is
	// logged when it changes and not at every sweep.
	kept map[[2]string]string
	// stopping are apps a stop is being sent to. They are left out of
	// the saved file, so a daemon that restarts mid-stop does not send
	// another.
	stopping map[[2]string]bool
}

type launchEntry struct {
	LaunchedAt time.Time `json:"launched_at"`
	// LastActive is the last time the device was leased or named by a
	// verb. The idle policy measures idleness from it.
	LastActive time.Time `json:"last_active"`
	// PID is the process spyder started. A process with any other id
	// was started by someone else and is left alone. 0 (a record made
	// before PIDs were kept) is never stopped.
	PID int `json:"pid,omitempty"`
	// Boot is the device's boot id at the launch, "" where the platform
	// does not say. A PID means nothing on another boot: where there is
	// a boot id, a record without the current one is never stopped.
	Boot string `json:"boot,omitempty"`
	// Holder is who held the device at the launch, "" for nobody, and
	// LeaseAt when they took it.
	Holder  string    `json:"holder,omitempty"`
	LeaseAt time.Time `json:"lease_at,omitzero"`
}

// lease identifies one acquisition of a device: the holder's name and
// when they took it. A renewal keeps the time. Taking the device again
// under the same name does not, so it inherits nothing, however the
// earlier lease ended (released, or expired while the daemon was down).
type lease struct {
	Owner string
	Since time.Time
}

func (l lease) is(o lease) bool { return l.Owner == o.Owner && l.Since.Equal(o.Since) }

func (e launchEntry) lease() lease { return lease{Owner: e.Holder, Since: e.LeaseAt} }

type launchedApp struct {
	entry    launchEntry
	DeviceID string
	BundleID string
}

func newLaunchRegistry(path string) *launchRegistry {
	r := &launchRegistry{path: path, apps: map[string]map[string]launchEntry{}}
	if path == "" {
		return r
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		slog.Warn("launch registry: read failed", "path", path, "error", err)
	default:
		if err := json.Unmarshal(data, &r.apps); err != nil {
			slog.Warn("launch registry: parse failed; starting empty", "path", path, "error", err)
			r.apps = map[string]map[string]launchEntry{}
		}
	}
	if r.dropDesktopLocked() {
		r.saveLocked()
	}
	return r
}

// desktopTarget reports whether a launch-registry device id names a
// desktop executable rather than a mobile device. A desktop entry's
// "device id" is its executable path (🎯T85), and the sweep can never
// resolve that path back to the desktop adapter, so such entries only
// ever failed, once a minute.
func desktopTarget(deviceID string) bool {
	return strings.HasPrefix(deviceID, "/") || filepath.IsAbs(deviceID)
}

// dropDesktopLocked removes desktop entries. It reports whether it
// removed anything.
func (r *launchRegistry) dropDesktopLocked() bool {
	changed := false
	for d := range r.apps {
		if desktopTarget(d) {
			slog.Info("launch registry: dropping desktop entry", "device", d)
			delete(r.apps, d)
			changed = true
		}
	}
	return changed
}

// DropDesktop removes desktop entries, including any recorded since
// the registry was loaded.
func (r *launchRegistry) DropDesktop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dropDesktopLocked() {
		r.saveLocked()
	}
}

// ForgetDevice drops every app recorded on a device that no longer
// exists, such as a deleted simulator.
func (r *launchRegistry) ForgetDevice(deviceID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.apps[deviceID]; !ok {
		return
	}
	delete(r.apps, deviceID)
	r.saveLocked()
}

// Note records a process spyder started.
func (r *launchRegistry) Note(deviceID, bundleID string, e launchEntry) {
	if r == nil || desktopTarget(deviceID) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.apps[deviceID] == nil {
		r.apps[deviceID] = map[string]launchEntry{}
	}
	if e.LastActive.IsZero() {
		e.LastActive = e.LaunchedAt
	}
	r.apps[deviceID][bundleID] = e
	delete(r.kept, [2]string{deviceID, bundleID})
	delete(r.stopping, [2]string{deviceID, bundleID})
	r.saveLocked()
}

// noteKept records why an app was left running and reports whether that
// is news.
func (r *launchRegistry) noteKept(deviceID, bundleID, why string) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := [2]string{deviceID, bundleID}
	if r.kept[key] == why {
		return false
	}
	if r.kept == nil {
		r.kept = map[[2]string]string{}
	}
	r.kept[key] = why
	return true
}

// Forget drops an app that has been stopped.
func (r *launchRegistry) Forget(deviceID, bundleID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.apps[deviceID][bundleID]; !ok {
		return
	}
	delete(r.apps[deviceID], bundleID)
	delete(r.kept, [2]string{deviceID, bundleID})
	delete(r.stopping, [2]string{deviceID, bundleID})
	if len(r.apps[deviceID]) == 0 {
		delete(r.apps, deviceID)
	}
	r.saveLocked()
}

// stopSent saves the file without an app that is about to be signalled.
// The record stays in memory until the stop's outcome is known. An error
// means the file still has it.
func (r *launchRegistry) stopSent(deviceID, bundleID string) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping == nil {
		r.stopping = map[[2]string]bool{}
	}
	key := [2]string{deviceID, bundleID}
	r.stopping[key] = true
	err := r.saveLocked()
	if err != nil {
		delete(r.stopping, key)
	}
	return err
}

// Touch marks a device as in use. It is not saved: losing a few
// minutes of activity on restart only delays the idle stop.
func (r *launchRegistry) Touch(deviceID string, now time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for b, e := range r.apps[deviceID] {
		if now.After(e.LastActive) {
			e.LastActive = now
			r.apps[deviceID][b] = e
		}
	}
}

// OnDevice lists the bundles spyder launched on a device.
func (r *launchRegistry) OnDevice(deviceID string) []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for b := range r.apps[deviceID] {
		out = append(out, b)
	}
	sort.Strings(out)
	return out
}

// Idle lists apps whose device has been inactive for at least idle.
func (r *launchRegistry) Idle(now time.Time, idle time.Duration) []launchedApp {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []launchedApp
	for d, bundles := range r.apps {
		for b, e := range bundles {
			if now.Sub(e.LastActive) >= idle {
				out = append(out, launchedApp{DeviceID: d, BundleID: b, entry: e})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DeviceID != out[j].DeviceID {
			return out[i].DeviceID < out[j].DeviceID
		}
		return out[i].BundleID < out[j].BundleID
	})
	return out
}

// Devices lists device ids with launched apps.
func (r *launchRegistry) Devices() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.apps))
	for d := range r.apps {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// saveLocked writes the file. A failure is logged here; only stopSent
// has to act on it.
func (r *launchRegistry) saveLocked() (err error) {
	if r.path == "" {
		return nil
	}
	defer func() {
		if err != nil {
			slog.Warn("launch registry: save failed", "path", r.path, "error", err)
		}
	}()
	saved := r.apps
	if len(r.stopping) > 0 {
		saved = map[string]map[string]launchEntry{}
		for device, apps := range r.apps {
			for bundle, e := range apps {
				if r.stopping[[2]string{device, bundle}] {
					continue
				}
				if saved[device] == nil {
					saved[device] = map[string]launchEntry{}
				}
				saved[device][bundle] = e
			}
		}
	}
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

func (r *launchRegistry) tracked(id, bundle string) launchEntry {
	if r == nil {
		return launchEntry{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.apps[id][bundle]
}

func (r *launchRegistry) candidates(id string, bundles []string) []launchedApp {
	var out []launchedApp
	for _, b := range bundles {
		out = append(out, launchedApp{DeviceID: id, BundleID: b, entry: r.tracked(id, b)})
	}
	return out
}
