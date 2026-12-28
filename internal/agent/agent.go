// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package agent supervises one native XCTest runner per tethered iOS
// device. The state machine is pure: USB, testmanagerd, and process
// I/O enter only through Probe and Effects, so tests drive every
// transition without a device.
package agent

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/devicelane"
)

// Runner bundles Spyder's installed XCTest agent.
const (
	RunnerBundle = "com.marcelocantos.spyder.AlertRunner.xctrunner"
	HostBundle   = "com.marcelocantos.spyder.AlertHost"
	// HoldTest is the resident XCTest that stays up so later clients
	// reuse the process instead of launching another runner.
	HoldTest = "AlertRunner.SystemAlertTests/testHoldAgent"
)

// MaxAttempts is the hard cap on relaunch and consent re-prompt
// attempts. Past this, supervision stops and does not report ready.
const MaxAttempts = 3

// Condition is the single bounded supervision state of one device.
type Condition string

const (
	CondStartup           Condition = "startup"
	CondReady             Condition = "ready"
	CondIdle              Condition = "idle"
	CondAuthorizationLost Condition = "authorization_lost"
	CondLocked            Condition = "locked"
	CondDisconnected      Condition = "disconnected"
	CondReconnected       Condition = "reconnected"
	CondRebooted          Condition = "rebooted"
	CondAgentFailure      Condition = "agent_failure"
	CondConsentRequired   Condition = "consent_required"
	// CondConsentPending is a live launch this daemon owns that is
	// waiting on the owner's Enable UI Automation approval (🎯T175).
	// Ticks neither relaunch it nor count it as a failed attempt.
	CondConsentPending Condition = "consent_pending"
	CondRetryExhausted Condition = "retry_exhausted"
)

// Mutation is an input or app-lifecycle change that requires the
// per-device owner.
type Mutation string

const (
	MutInput     Mutation = "input"
	MutLifecycle Mutation = "app_lifecycle"
)

// ErrNotOwner is returned when a caller does not hold the device.
var ErrNotOwner = errors.New("caller does not hold per-device automation ownership")

// ErrConsent is returned by Launch when Apple is asking the owner to
// allow UI automation. Supervision surfaces that; it does not dismiss it.
var ErrConsent = errors.New("apple UI automation consent is required")

// ErrConsentPending is returned by Launch when the launch is still
// alive and owned but waiting on the owner's approval. It wraps
// ErrConsent. The launch counts as one attempt however long it waits.
var ErrConsentPending = fmt.Errorf("%w: launch is waiting for approval on the device", ErrConsent)

// ErrLeftRunning is returned by StopAUT for an app it deliberately did
// not stop: someone else started it, or someone may be using it.
var ErrLeftRunning = errors.New("app left running")

// Runner is the identity of the on-device XCTest agent.
type Runner struct {
	BundleID   string `json:"bundle_id"`
	PID        int    `json:"pid"`
	InstallGen string `json:"install_gen"`
}

// Consent is Apple's UI-automation prompt. It is set only while the
// owner can act on it.
type Consent struct {
	Actionable bool   `json:"actionable"`
	Message    string `json:"message"`
}

// Snapshot is one device's supervision state.
type Snapshot struct {
	// Requested means an automation client has asked for this session and has not idled it.
	Requested     bool      `json:"-"`
	DeviceID      string    `json:"device_id"`
	Condition     Condition `json:"condition"`
	Runner        Runner    `json:"runner"`
	RunnerHealthy bool      `json:"runner_healthy"`
	AUTBundle     string    `json:"aut_bundle,omitempty"`
	AUTRunning    bool      `json:"aut_running"`
	// AUTNote says why the last Idle left the app under test running.
	AUTNote     string   `json:"aut_note,omitempty"`
	LeaseHeld   bool     `json:"lease_held"`
	HostSession bool     `json:"host_session"`
	Owner       string   `json:"owner,omitempty"`
	Ready       bool     `json:"ready"`
	BootID      string   `json:"boot_id,omitempty"`
	Consent     *Consent `json:"consent,omitempty"`
	// Recovery describes how to request a new prompt after the old one ended.
	Recovery string `json:"recovery,omitempty"`
	// ConsentPending is true while a live, owned launch waits on the
	// owner's approval. HostPID is that launch's host process.
	ConsentPending bool `json:"consent_pending"`
	HostPID        int  `json:"host_pid,omitempty"`
	// LastExit is the most recent resident launch exit: when, exit
	// status, and the tail of its output.
	LastExit    string `json:"last_exit,omitempty"`
	Attempts    int    `json:"attempts"`
	Relaunched  bool   `json:"relaunched"`
	Reinstalled bool   `json:"reinstalled"`
	Recovered   bool   `json:"recovered"`
	// Health is the operator record: last verified reply, blocker,
	// how long it has lasted, and the one recovery action.
	Health Health `json:"health,omitempty"`
}

// Observation is what a probe saw. The machine does not collect it.
type Observation struct {
	Tethered bool
	Locked   bool
	// LockKnown is false when the lock read failed. That is not an
	// unlock: supervision must not report ready, and it must not
	// treat the failure as CondLocked.
	LockKnown         bool
	BootID            string
	RunnerPID         int
	RunnerAlive       bool
	Authorized        bool
	ConsentRequired   bool
	ConsentActionable bool
	ConsentMessage    string
	// ConsentPending: a live launch this process owns is waiting on
	// approval. It is not a failure and must not be relaunched.
	ConsentPending bool
	HostPID        int
	LastExit       string
	Installed      bool
	InstallGen     string
	AUTBundle      string
	AUTRunning     bool
	HostSession    bool
	LeaseHeld      bool
	// ProbeFailed is a transport or read failure, not a runner that
	// answered "not ready". Supervision must not launch over it.
	ProbeFailed bool
	// Verified is a fresh DeviceKit (or runner) reply on this probe.
	Verified       bool
	VerifiedDetail string
}

// Effects are the only side effects supervision performs.
type Effects struct {
	Launch  func(deviceID string) (pid int, err error)
	Install func(deviceID string) (installGen string, err error)
	// StopAUT stops the app under test. It returns ErrLeftRunning for
	// one it must not stop.
	StopAUT         func(deviceID, bundle string) error
	DropHostSession func(deviceID string) error
	DropLease       func(deviceID string) error
	// ResetConsent forgets a recorded consent failure so the next pass
	// may launch again (🎯T175). It runs with the supervisor lock held
	// and must not call back into the supervisor.
	ResetConsent func(deviceID string)
}

// SupervisorArgs configures a Supervisor. Zero MaxAttempts selects
// MaxAttempts. A nil Probe or OwnerOf makes Ensure fail closed.
type SupervisorArgs struct {
	RunnerBundle string
	// RunnerBundleFor selects the runner per device when backends differ
	// (🎯T175). Empty results fall back to RunnerBundle.
	RunnerBundleFor func(deviceID string) string
	MaxAttempts     int
	Effects         Effects
	Probe           func(deviceID string) (Observation, error)
	// OwnerOf reports the reservation holder. ok is false when nobody
	// holds the device.
	OwnerOf func(deviceID string) (owner string, ok bool)
	// Now is the clock for BlockedSince and LastVerified. Nil is time.Now.
	Now func() time.Time
	// OnSnapshot runs after each public state change, with the lock
	// released. Nil skips it. Reconnect emits once, via NoteTether.
	OnSnapshot func(Snapshot)
}

// Supervisor is the shipped per-device XCTest agent supervisor.
type Supervisor struct {
	mu           sync.Mutex
	runnerBundle string
	bundleFor    func(deviceID string) string
	max          int
	effects      Effects
	probe        func(deviceID string) (Observation, error)
	ownerOf      func(deviceID string) (owner string, ok bool)
	now          func() time.Time
	onSnapshot   func(Snapshot)
	devices      map[string]*machine
}

type machine struct {
	id        string
	condition Condition
	runner    Runner
	healthy   bool
	autBundle string
	// autNote is why the last Idle left the app under test running.
	autNote    string
	autRunning bool
	lease      bool
	host       bool
	owner      string
	// launchFor is the reservation holder who asked for this pass.
	// Tick leaves it empty. It is cleared when the pass returns.
	launchFor          string
	newRequest         bool
	ready              bool
	consent            *Consent
	pending            bool
	hostPID            int
	lastExit           string
	attempts           int
	bootID             string
	idle               bool
	recovered          bool
	blocker            string
	blockedSince       time.Time
	lastVerified       time.Time
	lastVerifiedDetail string
	recovery           string
}

// NewSupervisor returns a supervisor whose devices start at startup
// and are not ready.
func NewSupervisor(args *SupervisorArgs) *Supervisor {
	if args == nil {
		args = &SupervisorArgs{}
	}
	max := args.MaxAttempts
	if max <= 0 {
		max = MaxAttempts
	}
	bundle := args.RunnerBundle
	if bundle == "" {
		bundle = RunnerBundle
	}
	return &Supervisor{
		runnerBundle: bundle,
		bundleFor:    args.RunnerBundleFor,
		max:          max,
		effects:      args.Effects,
		probe:        args.Probe,
		ownerOf:      args.OwnerOf,
		now:          args.Now,
		onSnapshot:   args.OnSnapshot,
		devices:      map[string]*machine{},
	}
}

func (s *Supervisor) bundle(id string) string {
	if s.bundleFor != nil {
		if b := s.bundleFor(id); b != "" {
			return b
		}
	}
	return s.runnerBundle
}

// freshBudget clears the attempt cap and any recorded consent failure.
// A reboot, a confirmed USB reconnect, and an attended Retry start a
// fresh budget. Ordinary ticks and startup enumeration retain the cap.
func (s *Supervisor) freshBudget(m *machine) {
	m.attempts = 0
	m.consent = nil
	if s.effects.ResetConsent != nil {
		s.effects.ResetConsent(m.id)
	}
}

func (s *Supervisor) machine(id string) *machine {
	m := s.devices[id]
	if m == nil {
		m = &machine{id: id, condition: CondStartup}
		s.devices[id] = m
	}
	return m
}

// HasOwner reports whether a client has taken the supervised session.
func (s *Supervisor) HasOwner(deviceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.devices[deviceID]
	return m != nil && m.owner != ""
}

// Snapshot returns the last state for a device.
func (s *Supervisor) Snapshot(deviceID string) (Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.devices[deviceID]
	if m == nil {
		return Snapshot{}, false
	}
	return m.snapshot(false, false), true
}

func (m *machine) snapshot(relaunched, reinstalled bool) Snapshot {
	var consent *Consent
	var recovery string
	if m.consent != nil {
		c := *m.consent
		consent = &c
	} else if m.condition == CondConsentRequired && !m.pending {
		recovery = m.recovery
		if recovery == "" {
			recovery = Action(BlockerConsentRequired, m.id)
		}
	}
	return Snapshot{
		DeviceID:       m.id,
		Requested:      m.owner != "" && !m.idle,
		Condition:      m.condition,
		Runner:         m.runner,
		RunnerHealthy:  m.healthy,
		AUTBundle:      m.autBundle,
		AUTNote:        m.autNote,
		AUTRunning:     m.autRunning,
		LeaseHeld:      m.lease,
		HostSession:    m.host,
		Owner:          m.owner,
		Ready:          m.ready,
		BootID:         m.bootID,
		Consent:        consent,
		Recovery:       recovery,
		ConsentPending: m.pending,
		HostPID:        m.hostPID,
		LastExit:       m.lastExit,
		Attempts:       m.attempts,
		Relaunched:     relaunched,
		Reinstalled:    reinstalled,
		Recovered:      m.recovered,
		Health: Health{
			LastVerified:       m.lastVerified,
			LastVerifiedDetail: m.lastVerifiedDetail,
			Blocker:            m.blocker,
			BlockedSince:       m.blockedSince,
			Recovery:           m.recovery,
		},
	}
}

func (s *Supervisor) holds(deviceID, owner string) error {
	if s.ownerOf == nil {
		return ErrNotOwner
	}
	holder, ok := s.ownerOf(deviceID)
	if !ok || holder == "" || owner == "" || holder != owner {
		return fmt.Errorf("%w", ErrNotOwner)
	}
	return nil
}

// holder is the reservation owner, when one is installed and reports a
// live hold. A nil ownerOf (unit tests) is not a hold.
func (s *Supervisor) holder(id string) (string, bool) {
	if s == nil || s.ownerOf == nil || id == "" {
		return "", false
	}
	owner, ok := s.ownerOf(id)
	if !ok || owner == "" {
		return "", false
	}
	return owner, true
}

// inLane runs fn while this device's lane is held, then emits the
// snapshot fn stored. Callers that already hold the lane use the
// *InLane methods; the mutex is not reentrant.
func (s *Supervisor) inLane(deviceID string, fn func() (Snapshot, error)) (snap Snapshot, err error) {
	defer func() { s.emit(snap) }()
	devicelane.With(deviceID, func() {
		snap, err = fn()
	})
	return snap, err
}

// Ensure admits an authorized client. A healthy runner is reused. A
// dead or unauthorized runner is the only case that relaunches, and
// only while the device is tethered, unlocked, and not waiting on consent.
func (s *Supervisor) Ensure(deviceID, owner string) (Snapshot, error) {
	return s.inLane(deviceID, func() (Snapshot, error) {
		return s.ensureInLane(deviceID, owner)
	})
}

func (s *Supervisor) ensureInLane(deviceID, owner string) (snap Snapshot, err error) {
	if err = s.holds(deviceID, owner); err != nil {
		return Snapshot{}, err
	}
	var obs Observation
	obs, err = s.observe(deviceID)
	if err != nil {
		snap, err = s.failProbe(deviceID, err)
		return snap, err
	}
	// The probe can take seconds. A reservation released meanwhile must
	// not start the runner for the previous holder.
	if err = s.holds(deviceID, owner); err != nil {
		return Snapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine(deviceID)
	m.newRequest = m.owner != owner || m.idle
	defer func() { m.newRequest = false }()
	m.owner = owner
	m.idle = false
	m.autNote = ""
	m.launchFor = owner
	defer func() { m.launchFor = "" }()
	snap, err = s.advance(m, obs, true)
	return snap, err
}

// Retry is an attended Ensure: the reservation holder is at the device
// and asks for a fresh attempt budget after RetryExhausted or a consent
// failure (🎯T175). Plain Ensure keeps the cap.
func (s *Supervisor) Retry(deviceID, owner string) (Snapshot, error) {
	return s.inLane(deviceID, func() (Snapshot, error) {
		if err := s.holds(deviceID, owner); err != nil {
			return Snapshot{}, err
		}
		s.mu.Lock()
		s.freshBudget(s.machine(deviceID))
		s.mu.Unlock()
		return s.ensureInLane(deviceID, owner)
	})
}

// Tick is the tether and liveness pass. It restarts only from a
// non-healthy runner, and only within the attempt cap. A probe error
// clears readiness and does not launch.
func (s *Supervisor) Tick(deviceID string) (Snapshot, error) {
	return s.inLane(deviceID, func() (Snapshot, error) {
		return s.tickInLane(deviceID)
	})
}

func (s *Supervisor) tickInLane(deviceID string) (snap Snapshot, err error) {
	obs, err := s.observe(deviceID)
	if err != nil {
		snap, err = s.failProbe(deviceID, err)
		return snap, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine(deviceID)
	snap, err = s.advance(m, obs, true)
	if err != nil {
		return snap, err
	}
	// A changed boot id is a reboot on this tick even when the device
	// is idle. idleLocked would replace CondRebooted with CondIdle
	// after the new id had already been absorbed, so the next tick
	// would not report the reboot either.
	if snap.Condition == CondRebooted {
		return snap, nil
	}
	if m.idle {
		// The app was Idle's one chance to stop. A pass that repeated
		// it would kill whatever someone has opened since.
		snap, err = s.idleLocked(m, false)
		return snap, err
	}
	return snap, nil
}

// Idle stops the app under test and drops any build lease and any
// host xcodebuild or testmanagerd session. A healthy runner is left
// in place. It probes first so the bundle launch_app recorded after
// the last ensure is the one that gets terminated.
func (s *Supervisor) Idle(deviceID, owner string) (Snapshot, error) {
	return s.inLane(deviceID, func() (Snapshot, error) {
		return s.idleInLane(deviceID, owner)
	})
}

func (s *Supervisor) idleInLane(deviceID, owner string) (snap Snapshot, err error) {
	if err = s.holds(deviceID, owner); err != nil {
		return Snapshot{}, err
	}
	obs, obsErr := s.observe(deviceID)
	if err = s.holds(deviceID, owner); err != nil {
		return Snapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine(deviceID)
	m.owner = owner
	if obsErr == nil {
		s.absorb(m, obs)
	}
	snap, err = s.idleLocked(m, true)
	return snap, err
}

func (s *Supervisor) idleLocked(m *machine, stopAUT bool) (Snapshot, error) {
	m.idle = true
	bundle := ""
	if stopAUT {
		bundle = m.autBundle
		m.autNote = ""
	}
	id := m.id
	s.mu.Unlock()
	var stopErr, hostErr, leaseErr error
	if s.effects.StopAUT != nil && bundle != "" {
		stopErr = s.effects.StopAUT(id, bundle)
	}
	if s.effects.DropHostSession != nil {
		hostErr = s.effects.DropHostSession(id)
	}
	if s.effects.DropLease != nil {
		leaseErr = s.effects.DropLease(id)
	}
	s.mu.Lock()
	switch {
	case errors.Is(stopErr, ErrLeftRunning):
		// Not a failure to go idle; the caller is told why.
		m.autNote, stopErr = stopErr.Error(), nil
	case stopErr == nil && stopAUT:
		m.autRunning = false
	}
	if hostErr == nil {
		m.host = false
	}
	if leaseErr == nil {
		m.lease = false
	}
	m.condition = CondIdle
	// Idle is not a client session. Ready stays false so a failure
	// cannot be reported as ready; RunnerHealthy still records the agent.
	m.ready = false
	m.recovered = false
	err := errors.Join(stopErr, hostErr, leaseErr)
	return m.snapshot(false, false), err
}

// Mutate rejects a caller that does not hold the device. Input and
// app-lifecycle mutations both go through this check.
func (s *Supervisor) Mutate(deviceID, owner string, kind Mutation) error {
	if kind != MutInput && kind != MutLifecycle {
		return fmt.Errorf("unknown automation mutation %q", kind)
	}
	if err := s.holds(deviceID, owner); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.devices[deviceID]
	if m != nil && m.owner != "" && m.owner != owner {
		return fmt.Errorf("%w", ErrNotOwner)
	}
	return nil
}

// NoteTether is the edge the USB listener calls. A reconnect is ready
// only when the probe shows a healthy authorized runner.
func (s *Supervisor) NoteTether(deviceID string, up bool) (Snapshot, error) {
	return s.inLane(deviceID, func() (Snapshot, error) {
		return s.noteTetherInLane(deviceID, up)
	})
}

func (s *Supervisor) noteTetherInLane(deviceID string, up bool) (snap Snapshot, err error) {
	if !up {
		s.mu.Lock()
		defer s.mu.Unlock()
		snap = s.applyLocked(s.machine(deviceID), CondDisconnected, Observation{})
		return snap, nil
	}
	obs, obsErr := s.observe(deviceID)
	if obsErr != nil {
		snap, err = s.failProbe(deviceID, obsErr)
		// The cable is up. "Reconnect USB" would be the wrong action.
		s.mu.Lock()
		m := s.machine(deviceID)
		if m.blocker == BlockerDisconnected {
			s.setBlocker(m, classifyFault(obsErr, true))
			m.recovery = ""
			if m.condition == CondDisconnected {
				m.condition = CondAgentFailure
			}
			snap = m.snapshot(false, false)
		}
		s.mu.Unlock()
		return snap, err
	}
	obs.Tethered = true
	s.mu.Lock()
	defer s.mu.Unlock()
	snap = s.applyLocked(s.machine(deviceID), CondReconnected, obs)
	return snap, nil
}

// Reconnect grants a fresh attempt after a real USB detach/attach and
// successful tunnel rebuild. A startup snapshot or duplicate attach must
// use NoteTether instead. Reset before probing so the host does not return
// the old consent failure. The next tick launches only if it is needed.
// A live reservation keeps the current budget: clearing it would let the
// next tick launch over the job that holds the device.
func (s *Supervisor) Reconnect(deviceID string) (Snapshot, error) {
	return s.inLane(deviceID, func() (Snapshot, error) {
		return s.reconnectInLane(deviceID)
	})
}

func (s *Supervisor) reconnectInLane(deviceID string) (Snapshot, error) {
	if _, held := s.holder(deviceID); !held {
		s.mu.Lock()
		s.freshBudget(s.machine(deviceID))
		s.mu.Unlock()
	}
	return s.noteTetherInLane(deviceID, true)
}

// Apply lands a named condition in exactly one bounded state.
func (s *Supervisor) Apply(deviceID string, c Condition, obs Observation) (snap Snapshot) {
	defer func() { s.emit(snap) }()
	devicelane.With(deviceID, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		snap = s.applyLocked(s.machine(deviceID), c, obs)
	})
	return snap
}

func (s *Supervisor) applyLocked(m *machine, c Condition, obs Observation) Snapshot {
	s.absorb(m, obs)
	m.condition = c
	m.recovered = false
	m.ready = false
	switch c {
	case CondReconnected:
		if obs.Tethered && obs.RunnerAlive && obs.Authorized && obs.LockKnown && !obs.Locked && !obs.ConsentRequired && !obs.ProbeFailed {
			m.ready = true
			m.recovered = true
			m.healthy = true
			s.noteVerified(m, obs)
		} else {
			m.ready = false
			m.recovered = false
		}
	case CondRebooted:
		m.runner.PID = 0
		m.healthy = false
		m.ready = false
	case CondDisconnected:
		m.ready = false
		s.markHuman(m, BlockerDisconnected)
	case CondLocked:
		m.ready = false
		s.markHuman(m, BlockerLocked)
	case CondConsentRequired:
		m.ready = false
		if obs.ConsentRequired && obs.ConsentActionable {
			msg := obs.ConsentMessage
			if msg == "" {
				msg = ErrConsentPending.Error()
			}
			m.consent = &Consent{Actionable: true, Message: msg}
			s.markHuman(m, BlockerConsentPending)
		} else {
			m.consent = nil
			s.markHuman(m, BlockerConsentRequired)
		}
	case CondReady:
		m.ready = m.healthy && obs.Authorized && obs.Tethered && obs.LockKnown && !obs.Locked && !obs.ProbeFailed
		if m.ready {
			s.noteVerified(m, obs)
		}
	case CondAuthorizationLost:
		m.ready = false
		if !HumanBlocker(m.blocker) {
			s.setBlocker(m, BlockerAuthorizationLost)
			m.recovery = ""
		}
	default:
		m.ready = false
	}
	return m.snapshot(false, false)
}

func (s *Supervisor) absorb(m *machine, obs Observation) {
	if obs.BootID != "" && m.bootID != "" && obs.BootID != m.bootID {
		m.condition = CondRebooted
		m.runner.PID = 0
		m.healthy = false
		m.ready = false
		// Apple asks again after a reboot. Give that boot its own budget.
		s.freshBudget(m)
	}
	if obs.BootID != "" {
		m.bootID = obs.BootID
	}
	if obs.AUTBundle != "" {
		m.autBundle = obs.AUTBundle
	}
	m.autRunning = obs.AUTRunning
	m.lease = obs.LeaseHeld
	m.hostPID = obs.HostPID
	m.pending = obs.ConsentPending
	if obs.LastExit != "" {
		m.lastExit = obs.LastExit
	}
	if !obs.ConsentRequired && !obs.ConsentPending {
		// Nothing is asking any more: drop the old prompt text.
		m.consent = nil
	}
	m.host = obs.HostSession
	if obs.RunnerAlive {
		m.runner = Runner{BundleID: s.bundle(m.id), PID: obs.RunnerPID, InstallGen: obs.InstallGen}
		m.healthy = obs.Authorized && !obs.ConsentRequired
	} else {
		// An installed bundle can outlive many runner processes.
		m.runner.PID = 0
		m.healthy = false
		if obs.InstallGen != "" {
			m.runner.InstallGen = obs.InstallGen
			m.runner.BundleID = s.bundle(m.id)
		}
	}
}

func (s *Supervisor) advance(m *machine, obs Observation, relaunch bool) (Snapshot, error) {
	if obs.BootID != "" && m.bootID != "" && obs.BootID != m.bootID {
		// Stay rebooted for this observation. Falling through relaunched
		// the runner and returned CondReady on the same call.
		return s.applyLocked(m, CondRebooted, obs), nil
	}
	s.absorb(m, obs)
	switch {
	case !obs.Tethered:
		return s.applyLocked(m, CondDisconnected, obs), nil
	case obs.Locked:
		return s.applyLocked(m, CondLocked, obs), nil
	case !obs.LockKnown:
		return s.applyLocked(m, CondAgentFailure, obs), nil
	case obs.ConsentPending:
		return s.notePending(m, obs), nil
	case obs.ConsentRequired:
		// A missed prompt cannot be approved. Only renew it for a client
		// still holding the reservation. Never reset the repair budget or
		// replace a live prompt, even if several ticks observe it.
		// A missed window is not a new request. Wait for the next
		// unlock or a new job before trying to present it again.
		if (m.condition == CondLocked || m.newRequest) && relaunch && !obs.ConsentActionable && !obs.ProbeFailed && !m.idle && m.owner != "" && m.attempts < s.max && s.holds(m.id, m.owner) == nil {
			if s.effects.ResetConsent != nil {
				s.effects.ResetConsent(m.id)
			}
			previous := m.launchFor
			m.launchFor = m.owner
			defer func() { m.launchFor = previous }()
			return s.relaunch(m, obs)
		}
		return s.noteConsent(m, obs)
	case obs.ProbeFailed:
		m.ready = false
		m.healthy = false
		if m.condition == CondReady || m.condition == CondStartup || m.condition == "" {
			m.condition = CondAgentFailure
		}
		if !HumanBlocker(m.blocker) {
			s.setBlocker(m, BlockerProbeFailed)
			m.recovery = ""
		}
		return m.snapshot(false, false), nil
	case obs.RunnerAlive && obs.Authorized:
		m.condition = CondReady
		m.ready = true
		m.healthy = true
		m.consent = nil
		m.pending = false
		m.attempts = 0
		m.recovered = false
		m.runner = Runner{BundleID: s.bundle(m.id), PID: obs.RunnerPID, InstallGen: obs.InstallGen}
		s.noteVerified(m, obs)
		return m.snapshot(false, false), nil
	case relaunch && (!obs.RunnerAlive || !obs.Authorized):
		return s.relaunch(m, obs)
	default:
		if !obs.Authorized {
			return s.applyLocked(m, CondAuthorizationLost, obs), nil
		}
		return s.applyLocked(m, CondAgentFailure, obs), nil
	}
}

// notePending holds a live launch that waits on approval. No attempt is
// counted and nothing is relaunched: the launch already counted once.
func (s *Supervisor) notePending(m *machine, obs Observation) Snapshot {
	m.condition = CondConsentPending
	m.pending = true
	m.ready = false
	m.healthy = false
	msg := obs.ConsentMessage
	if msg == "" {
		msg = ErrConsentPending.Error()
	}
	m.consent = &Consent{Actionable: true, Message: msg}
	s.markHuman(m, BlockerConsentPending)
	return m.snapshot(false, false)
}

// noteConsent records a launch that ended on Apple's consent gate.
// Observing it again on a tick is not another attempt; only a launch
// counts (🎯T175). It is not relaunched until reconnect, reboot or retry.
func (s *Supervisor) noteConsent(m *machine, obs Observation) (Snapshot, error) {
	m.condition = CondConsentRequired
	m.ready = false
	m.healthy = false
	if obs.ConsentActionable {
		msg := obs.ConsentMessage
		if msg == "" {
			msg = ErrConsent.Error()
		}
		m.consent = &Consent{Actionable: true, Message: msg}
		s.markHuman(m, BlockerConsentPending)
	} else {
		m.consent = nil
		s.markHuman(m, BlockerConsentRequired)
	}
	return m.snapshot(false, false), nil
}

// mayLaunch is the reservation gate for installing or starting a runner.
// It runs inside the device lane, from relaunch, so Tick, Ensure, Retry
// and Attend all inherit it. A held reservation blocks every path except
// the pass the holder opened with Ensure or Retry.
func (s *Supervisor) mayLaunch(m *machine) bool {
	holder, held := s.holder(m.id)
	if !held {
		return true
	}
	return holder != "" && m.launchFor == holder
}

func (s *Supervisor) relaunch(m *machine, obs Observation) (Snapshot, error) {
	if !s.mayLaunch(m) {
		m.ready = false
		m.healthy = false
		if m.condition == CondReady || m.condition == CondStartup || m.condition == "" {
			m.condition = CondAgentFailure
		}
		return m.snapshot(false, false), nil
	}
	if m.attempts >= s.max {
		m.condition = CondRetryExhausted
		m.ready = false
		m.healthy = false
		m.consent = nil
		s.markHuman(m, BlockerRetryExhausted)
		return m.snapshot(false, false), nil
	}
	id := m.id
	reinstalled := false
	if !obs.Installed && s.effects.Install != nil {
		s.mu.Unlock()
		gen, err := s.effects.Install(id)
		s.mu.Lock()
		if err != nil {
			m.attempts++
			m.ready = false
			m.healthy = false
			if m.attempts >= s.max {
				m.condition = CondRetryExhausted
				s.markHuman(m, BlockerRetryExhausted)
			} else {
				m.condition = CondAgentFailure
				s.noteMachineFault(m, classifyFault(err, false))
			}
			return m.snapshot(false, false), nil
		}
		reinstalled = true
		obs.InstallGen = gen
		obs.Installed = true
		m.runner.InstallGen = gen
	}
	if s.effects.Launch == nil {
		m.attempts++
		m.ready = false
		if m.attempts >= s.max {
			m.condition = CondRetryExhausted
			s.markHuman(m, BlockerRetryExhausted)
		} else {
			m.condition = CondAgentFailure
			s.noteMachineFault(m, BlockerRunner)
		}
		return m.snapshot(false, reinstalled), nil
	}
	s.mu.Unlock()
	pid, err := s.effects.Launch(id)
	s.mu.Lock()
	if err != nil {
		m.attempts++
		if errors.Is(err, ErrConsentPending) {
			obs.ConsentPending = true
			obs.ConsentMessage = err.Error()
			snap := s.notePending(m, obs)
			snap.Relaunched = true
			snap.Reinstalled = reinstalled
			return snap, nil
		}
		if errors.Is(err, ErrConsent) {
			obs.ConsentRequired = true
			// Launch ended: there is no longer a live prompt to approve.
			obs.ConsentActionable = false
			if obs.ConsentMessage == "" {
				obs.ConsentMessage = err.Error()
			}
			snap, cerr := s.noteConsent(m, obs)
			snap.Reinstalled = reinstalled
			return snap, cerr
		}
		if m.attempts >= s.max {
			m.condition = CondRetryExhausted
			m.consent = nil
			s.markHuman(m, BlockerRetryExhausted)
		} else {
			m.condition = CondAgentFailure
			s.noteMachineFault(m, classifyFault(err, false))
		}
		m.ready = false
		m.healthy = false
		return m.snapshot(true, reinstalled), nil
	}
	m.attempts = 0
	m.condition = CondReady
	m.ready = true
	m.healthy = true
	m.consent = nil
	m.pending = false
	m.runner = Runner{BundleID: s.bundle(m.id), PID: pid, InstallGen: obs.InstallGen}
	s.noteVerified(m, obs)
	return m.snapshot(true, reinstalled), nil
}

func (s *Supervisor) noteMachineFault(m *machine, blocker string) {
	if HumanBlocker(m.blocker) {
		return
	}
	s.setBlocker(m, blocker)
	m.recovery = ""
}

func (s *Supervisor) observe(deviceID string) (Observation, error) {
	if s.probe == nil {
		return Observation{}, errors.New("automation probe is not configured")
	}
	return s.probe(deviceID)
}
