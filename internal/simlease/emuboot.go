// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package simlease

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/requester"
)

// Emulator boot records (🎯T307) put an Android emulator started by
// emu_boot in the lease book, so `sim_leases` shows who started it.
// They are descriptive only: a boot record has no TTL and the lease
// reaper skips it. Stopping an idle emulator is the idle-halt watcher's
// job (internal/vdevidle, 🎯T308), which reads the record to say who
// started the emulator it halts. emu_shutdown removes the record, and a
// record whose emulator is gone is dropped when the book is next listed.

// bootRecordGrace is how long a record whose pid is unknown may go
// without its emulator showing before it is dropped; the emulator takes a
// moment to appear in the process table after emu_boot returns.
const bootRecordGrace = time.Minute

// EmulatorLister reports the running emulators by AVD name with their
// qemu pid. An AndroidHost may implement it.
type EmulatorLister interface {
	RunningEmulators(ctx context.Context) (map[string]int, error)
}

// RunningEmulators implements EmulatorLister from the process table.
func (a *FSAndroid) RunningEmulators(ctx context.Context) (map[string]int, error) {
	return psEmulators(ctx)
}

// EmulatorBoot describes an emulator that was just started.
type EmulatorBoot struct {
	AVD string
	// PID is the process emu_boot started (the emulator launcher); the
	// qemu pid replaces it once it shows. Zero when unknown.
	PID       int
	Owner     string
	Project   string
	Requester *requester.Info
}

// RecordEmulatorBoot adds (or replaces, for the same AVD) a boot record.
func (m *Manager) RecordEmulatorBoot(b EmulatorBoot) Lease {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, l := range m.leases {
		if l.Descriptive && l.AVD == b.AVD {
			delete(m.leases, id)
		}
	}
	now := m.now()
	l := &Lease{
		ID:          newID(),
		Name:        b.AVD,
		AVD:         b.AVD,
		PID:         b.PID,
		Owner:       b.Owner,
		Project:     b.Project,
		Requester:   copyRequester(b.Requester),
		Action:      ActionBooted,
		Descriptive: true,
		AcquiredAt:  now,
		RenewedAt:   now,
	}
	m.leases[l.ID] = l
	m.mustPersistLocked()
	return *l
}

// ForgetEmulator removes the boot record for avd, if any.
func (m *Manager) ForgetEmulator(avd string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for id, l := range m.leases {
		if l.Descriptive && l.AVD == avd {
			delete(m.leases, id)
			changed = true
		}
	}
	if changed {
		m.mustPersistLocked()
	}
}

// BootRecord returns the boot record for avd, if any.
func (m *Manager) BootRecord(avd string) (Lease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.leases {
		if l.Descriptive && l.AVD == avd {
			return *l, true
		}
	}
	return Lease{}, false
}

// ActiveLease returns the simulator lease (not a boot record) on udid,
// if any.
func (m *Manager) ActiveLease(udid string) (Lease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.leases {
		if !l.Descriptive && strings.EqualFold(l.UDID, udid) {
			return *l, true
		}
	}
	return Lease{}, false
}

// ProvenanceOf returns what spyder remembers about a simulator (by UDID)
// or AVD (by name).
func (m *Manager) ProvenanceOf(id string) (Provenance, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.prov[provKey(id)]
	if !ok {
		return Provenance{}, false
	}
	return *p, true
}

// pidAlive reports whether a process with pid exists.
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// sweepEmulatorRecords refreshes each boot record's pid to the AVD's
// running qemu process and drops records whose emulator has gone. It
// never touches an emulator.
func (m *Manager) sweepEmulatorRecords(ctx context.Context) {
	m.mu.Lock()
	hasRecords := false
	for _, l := range m.leases {
		if l.Descriptive {
			hasRecords = true
			break
		}
	}
	m.mu.Unlock()
	if !hasRecords {
		return
	}
	var running map[string]int
	haveRunning := false
	if lister, ok := m.android.(EmulatorLister); ok {
		if r, err := lister.RunningEmulators(ctx); err == nil {
			running, haveRunning = r, true
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for id, l := range m.leases {
		if !l.Descriptive {
			continue
		}
		if pid, ok := running[strings.TrimSpace(l.AVD)]; haveRunning && ok {
			if l.PID != pid {
				l.PID, changed = pid, true
			}
			continue
		}
		gone := false
		switch {
		case l.PID > 0 && !m.alive(l.PID):
			gone = true
		case l.PID == 0 && haveRunning && m.now().Sub(l.AcquiredAt) > bootRecordGrace:
			gone = true
		}
		if gone {
			delete(m.leases, id)
			changed = true
		}
	}
	if changed {
		m.mustPersistLocked()
	}
}
