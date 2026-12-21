// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/devicelane"
)

// Blocker tokens are the operator-facing reason a device is not ready.
// Human blockers are the only ones that ask a person to act.
const (
	BlockerConsentPending    = "consent_pending"
	BlockerConsentRequired   = "consent_required"
	BlockerLocked            = "locked"
	BlockerDisconnected      = "disconnected"
	BlockerProbeFailed       = "probe_failed"
	BlockerRunner            = "runner"
	BlockerTransport         = "transport"
	BlockerRetryExhausted    = "retry_exhausted"
	BlockerAuthorizationLost = "authorization_lost"
)

// approvalWindow is how long XCTest keeps an Enable UI Automation prompt.
// Spyder's own consent window is longer; the prompt the owner can tap is not.
const approvalWindow = "60 s"

// Health is the per-device record the status surface shows: the last
// verified DeviceKit reply, the current blocker, when it began, and the
// one recovery action.
type Health struct {
	LastVerified       time.Time `json:"last_verified,omitempty"`
	LastVerifiedDetail string    `json:"last_verified_detail,omitempty"`
	Blocker            string    `json:"blocker,omitempty"`
	BlockedSince       time.Time `json:"blocked_since,omitempty"`
	Recovery           string    `json:"recovery,omitempty"`
}

// RestorePoint is a device's supervision record from the previous
// process. Ready is never restored: only a fresh probe may set it.
type RestorePoint struct {
	Condition          Condition
	Attempts           int
	Blocker            string
	BlockedSince       time.Time
	LastVerified       time.Time
	LastVerifiedDetail string
	Recovery           string
}

// HumanBlocker reports whether a person has to act before the device
// can become ready. Machine repairs (probe, runner, transport) are not.
func HumanBlocker(blocker string) bool {
	switch blocker {
	case BlockerConsentPending, BlockerConsentRequired, BlockerLocked, BlockerDisconnected, BlockerRetryExhausted:
		return true
	default:
		return false
	}
}

// Action is the one thing a person should do for this blocker. name is
// the device alias when one is known, otherwise the id.
func Action(blocker, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "the device"
	}
	quoted := quoteName(name)
	switch blocker {
	case BlockerConsentPending:
		return fmt.Sprintf("Tap Allow on %s within %s", name, approvalWindow)
	case BlockerConsentRequired:
		return fmt.Sprintf("Run `spyder agent retry %s` while holding the device, then tap Allow within %s", quoted, approvalWindow)
	case BlockerLocked:
		return fmt.Sprintf("Unlock %s", name)
	case BlockerDisconnected:
		return fmt.Sprintf("Reconnect USB to %s", name)
	case BlockerRetryExhausted:
		return fmt.Sprintf("Repairs for %s are exhausted. Run `spyder agent retry %s` while holding the device, then tap Allow within %s", name, quoted, approvalWindow)
	default:
		return ""
	}
}

// Command is the owner shell command for blockers that have one, without
// the surrounding sentence. Notices put the full Action sentence in the
// body. jevons --action is an HTTPS link, so this command is not sent there.
func Command(blocker, name string) string {
	switch blocker {
	case BlockerConsentRequired, BlockerRetryExhausted:
		return "spyder agent retry " + quoteName(strings.TrimSpace(name))
	default:
		return ""
	}
}

// quoteName quotes a device name the owner will paste into a shell.
func quoteName(name string) string {
	if name == "" {
		return strconv.Quote("device")
	}
	if strings.ContainsAny(name, " \t\n\"'\\$`!&|;<>()*?[]{}") {
		return strconv.Quote(name)
	}
	return name
}

func (s *Supervisor) clock() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Supervisor) emit(snap Snapshot) {
	if s == nil || s.onSnapshot == nil || snap.DeviceID == "" {
		return
	}
	if snap.Requested {
		snap.Requested = s.holds(snap.DeviceID, snap.Owner) == nil
	}
	s.onSnapshot(snap)
}

// setBlocker changes the blocker. BlockedSince moves only when the
// token changes, so a later tick of the same incident does not look new.
func (s *Supervisor) setBlocker(m *machine, blocker string) {
	if m.blocker == blocker {
		return
	}
	m.blocker = blocker
	if blocker == "" {
		m.blockedSince = time.Time{}
		return
	}
	m.blockedSince = s.clock()
}

func (s *Supervisor) markHuman(m *machine, blocker string) {
	s.setBlocker(m, blocker)
	m.recovery = Action(blocker, m.id)
}

func (s *Supervisor) noteVerified(m *machine, obs Observation) {
	m.lastVerified = s.clock()
	switch {
	case obs.VerifiedDetail != "":
		m.lastVerifiedDetail = obs.VerifiedDetail
	case obs.RunnerPID > 0:
		m.lastVerifiedDetail = fmt.Sprintf("runner pid %d answering", obs.RunnerPID)
	default:
		m.lastVerifiedDetail = "runner answering"
	}
	s.setBlocker(m, "")
	m.recovery = ""
}

// failProbe drops readiness when the probe itself failed. It does not
// launch, and it does not replace a blocker that already needs a person.
func (s *Supervisor) failProbe(id string, probeErr error) (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine(id)
	m.ready = false
	m.healthy = false
	if m.condition == CondReady || m.condition == CondStartup || m.condition == "" {
		m.condition = CondAgentFailure
	}
	if !HumanBlocker(m.blocker) {
		s.setBlocker(m, classifyFault(probeErr, true))
		m.recovery = ""
	}
	return m.snapshot(false, false), probeErr
}

// classifyFault maps an error onto a machine blocker. Probe failures
// stay probe_failed unless the text names the tunnel; a launch failure
// is a runner fault on the same rule.
func classifyFault(err error, probe bool) string {
	msg := ""
	if err != nil {
		msg = strings.ToLower(err.Error())
	}
	if strings.Contains(msg, "tunnel") || strings.Contains(msg, "transport") || strings.Contains(msg, "usbmux") {
		return BlockerTransport
	}
	if probe {
		return BlockerProbeFailed
	}
	return BlockerRunner
}

// Attend is the owner's retry. It does not require the caller to hold
// a reservation. It refuses while someone else does, so the approval
// prompt is not sent over a job. The 60 s window begins while the
// owner is holding the unlocked device.
func (s *Supervisor) Attend(deviceID string) (Snapshot, error) {
	return s.inLane(deviceID, func() (Snapshot, error) {
		return s.attendInLane(deviceID)
	})
}

func (s *Supervisor) attendInLane(deviceID string) (snap Snapshot, err error) {
	if deviceID == "" {
		return Snapshot{}, errors.New("device is required")
	}
	if holder, held := s.holder(deviceID); held {
		return Snapshot{}, fmt.Errorf("device %s is reserved by %s; retry when that reservation ends", deviceID, holder)
	}
	s.mu.Lock()
	s.freshBudget(s.machine(deviceID))
	s.mu.Unlock()
	obs, obsErr := s.observe(deviceID)
	if obsErr != nil {
		snap, err = s.failProbe(deviceID, obsErr)
		return snap, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine(deviceID)
	m.idle = false
	snap, err = s.advance(m, obs, true)
	return snap, err
}

// Restore installs a record from the previous process. Ready and
// healthy stay false until a later probe verifies the runner.
func (s *Supervisor) Restore(deviceID string, p RestorePoint) (snap Snapshot) {
	defer func() { s.emit(snap) }()
	devicelane.With(deviceID, func() {
		snap = s.restoreInLane(deviceID, p)
	})
	return snap
}

func (s *Supervisor) restoreInLane(deviceID string, p RestorePoint) (snap Snapshot) {
	if deviceID == "" {
		return Snapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine(deviceID)
	if p.Condition != "" {
		m.condition = p.Condition
	}
	m.attempts = p.Attempts
	m.blocker = p.Blocker
	m.blockedSince = p.BlockedSince
	m.lastVerified = p.LastVerified
	m.lastVerifiedDetail = p.LastVerifiedDetail
	m.recovery = p.Recovery
	m.ready = false
	m.healthy = false
	m.consent = nil
	m.pending = false
	if p.Condition == CondConsentRequired || p.Blocker == BlockerConsentRequired {
		m.condition = CondConsentRequired
		m.blocker = BlockerConsentRequired
		if m.recovery == "" {
			m.recovery = Action(BlockerConsentRequired, deviceID)
		}
		if m.blockedSince.IsZero() {
			m.blockedSince = s.clock()
		}
	}
	if p.Condition == CondRetryExhausted || p.Blocker == BlockerRetryExhausted {
		m.condition = CondRetryExhausted
		m.blocker = BlockerRetryExhausted
		if m.attempts < s.max {
			m.attempts = s.max
		}
		if m.recovery == "" {
			m.recovery = Action(BlockerRetryExhausted, deviceID)
		}
	}
	snap = m.snapshot(false, false)
	return snap
}

// Snapshots copies every device record. Callers use it to persist
// health. It does not emit.
func (s *Supervisor) Snapshots() []Snapshot {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Snapshot, 0, len(s.devices))
	for _, m := range s.devices {
		out = append(out, m.snapshot(false, false))
	}
	return out
}
