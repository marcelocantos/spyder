// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package pending holds actions that run on a device the next time it
// connects (🎯T313) or becomes usable (🎯T314): "when the Fold is plugged
// in, install this build, launch it and tell that thread", or "tell me
// when the A9 is unlocked". The daemon holds them durably, so no agent
// has to stay awake and nobody has to report a device's state by hand. The package owns the record, its lifecycle
// and persistence; waiting for the device, running the script and
// delivering the report are supplied by the caller.
package pending

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
)

const (
	DefaultTTL = 24 * time.Hour
	MaxTTL     = 7 * 24 * time.Hour
	maxActive  = 64
	// maxOutputBytes bounds the script output kept in the record and
	// sent in the report.
	maxOutputBytes = 4000
	// waitRetry spaces retries when the device wait itself fails (adb
	// missing, usbmux down) rather than the device being absent.
	waitRetry = 5 * time.Second
	// reportAttempts and reportBackoff bound report delivery.
	reportAttempts = 5
	reportBackoff  = 2 * time.Second
)

// readyPoll spaces readiness probes while a connected device is still
// locked or booting. A variable so tests can shorten it.
var readyPoll = 3 * time.Second

// idlePoll spaces probes of a usable device that someone is using.
var idlePoll = 10 * time.Second

// What an action waits for. WhenUsable is the default for new actions;
// an action stored before 🎯T314 has no When and waits for a connection.
const (
	WhenConnected = "connected" // connected and authorised
	WhenUsable    = "usable"    // also booted and not locked behind a credential
	// WhenIdle also waits for the owner to be away (🎯T315): nobody else
	// holds a lease, the screen is off or locked or untouched for a
	// while, and the app is not open in front of someone.
	WhenIdle = "idle"
)

// States. waiting and running are active; the rest are final.
const (
	StateWaiting   = "waiting"
	StateRunning   = "running"
	StateDone      = "done"
	StateFailed    = "failed"
	StateExpired   = "expired"
	StateCancelled = "cancelled"
)

// Action is one pending action as listed. It omits the webhook URL:
// T3 webhook URLs are bearer credentials.
type Action struct {
	ID       string `json:"id"`
	Device   string `json:"device"`
	DeviceID string `json:"device_id"`
	Platform string `json:"platform"`
	// When is WhenConnected, WhenUsable or WhenIdle; empty means WhenConnected.
	When string `json:"when,omitempty"`
	// Script is empty for an action that only reports the transition.
	Script string            `json:"script,omitempty"`
	Params map[string]string `json:"params,omitempty"`
	// Note is the registrar's one-line description, used in the report.
	Note       string `json:"note,omitempty"`
	T3Thread   string `json:"t3_thread,omitempty"`
	HasWebhook bool   `json:"has_webhook,omitempty"`
	State      string `json:"state"`
	// Blocked says why a waiting action has not fired although its
	// device is connected, such as "locked behind a PIN".
	Blocked    string     `json:"blocked,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	// Replayable says the script may be run again from the top after an
	// interrupted run: the install/launch shorthand, or no script at all.
	// Any other script is assumed not to be, and a run the daemon's stop
	// cut short ends as failed instead of starting over.
	Replayable bool `json:"replayable,omitempty"`
	// Steps are the steps of the plan that a run has recorded (Mark): an
	// install that finished, a launch that was about to be sent. A run
	// that resumes after the daemon stopped skips them, so the app is
	// not opened over its owner a second time.
	Steps []string `json:"steps,omitempty"`
	// Attempts counts runs started.
	Attempts    int    `json:"attempts,omitempty"`
	Output      string `json:"output,omitempty"`
	Error       string `json:"error,omitempty"`
	Reported    bool   `json:"reported,omitempty"`
	ReportError string `json:"report_error,omitempty"`
}

// Active reports whether the action is still waiting or running.
func (a Action) Active() bool { return a.State == StateWaiting || a.State == StateRunning }

type record struct {
	Action
	WebhookURL string `json:"webhook_url,omitempty"`
}

// Request registers an action.
type Request struct {
	Device     string
	DeviceID   string
	Platform   string
	When       string
	Script     string
	Replayable bool
	Params     map[string]string
	Note       string
	T3Thread   string
	WebhookURL string
	TTL        time.Duration
}

// NotYet is the error Run returns when, asked again under the device's
// gate immediately before the action's first change to the device, the
// condition the action waited for no longer holds: the owner came back.
// Nothing was changed. The action goes back to waiting.
type NotYet struct{ Reason string }

func (e *NotYet) Error() string { return "not yet: " + e.Reason }

// Expired is the error Run returns when the action's deadline passed
// while it waited for the device's reservation. Nothing was changed.
type Expired struct{ Reason string }

func (e *Expired) Error() string { return e.Reason }

// Report is what Args.Report delivers: the finished action and, when
// one was registered, its webhook.
type Report struct {
	Action     Action
	WebhookURL string
}

// Args wires a Manager to the daemon.
type Args struct {
	// Path is the JSON store.
	Path string
	// Wait returns when the device is connected and authorised,
	// including when it already is. It returns promptly when ctx ends.
	Wait func(ctx context.Context, platform, id string) error
	// Ready reports whether a connected device is usable, and if not,
	// why. An error means the device could not be asked; the job goes
	// back to waiting for it to connect.
	Ready func(ctx context.Context, platform, id string) (ok bool, reason string, err error)
	// Reachable permits an idle Android install behind a secure lock.
	Reachable func(ctx context.Context, platform, id string) (ok bool, reason string, err error)
	// Idle reports whether the owner is away from a usable device, and if
	// not, why. Used by when=idle; nil means always idle.
	Idle func(ctx context.Context, a Action) (ok bool, reason string, err error)
	// Run executes the action's script on its device and returns the
	// script's output, or the tool's own error. It returns *NotYet or
	// *Expired, having changed nothing, when the action should go back to
	// waiting or has run out of time; a.ExpiresAt bounds any wait it makes
	// before it starts.
	Run func(ctx context.Context, a Action) (string, error)
	// Report delivers the outcome to the thread and/or webhook.
	Report func(ctx context.Context, r Report) error
}

type Manager struct {
	args    Args
	mu      sync.Mutex
	records map[string]record
	jobs    map[string]context.CancelFunc
	wake    chan struct{}
	// unsaved is set while the file is older than memory because a save
	// failed, and cleared by the next save that succeeds.
	unsaved bool
	// interrupted lists actions Open ended because the daemon stopped
	// while they ran; Run reports them.
	interrupted []string
}

// Open loads the store. An action that was running when the daemon
// stopped goes back to waiting only when its script is Replayable (the
// install/launch shorthand, or none). Any other script may already have
// done part of its work, and running it again from the top could do that
// part twice, so the action ends as failed and says so in its report.
func Open(args *Args) (*Manager, error) {
	m := &Manager{args: *args, records: map[string]record{}, jobs: map[string]context.CancelFunc{}, wake: make(chan struct{}, 1)}
	b, err := os.ReadFile(args.Path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &m.records); err != nil {
		return nil, fmt.Errorf("decode pending actions: %w", err)
	}
	if m.records == nil {
		m.records = map[string]record{}
	}
	for id, r := range m.records {
		if id != r.ID || r.DeviceID == "" {
			return nil, fmt.Errorf("invalid pending action %q", id)
		}
		if r.State != StateRunning {
			continue
		}
		if r.Replayable || strings.TrimSpace(r.Script) == "" {
			r.State = StateWaiting
			r.Error = "daemon restarted while the action ran; it runs again on the next connect"
		} else {
			now := time.Now()
			r.State, r.FinishedAt = StateFailed, &now
			r.Error = "the daemon stopped while the script ran. It was not run again: part of it may already have happened on " + r.Device + ", and a script is not assumed safe to repeat. Check the device and register the action again if it is"
			m.interrupted = append(m.interrupted, id)
		}
		m.records[id] = r
	}
	if len(m.interrupted) > 0 {
		if err := m.saveLocked(); err != nil {
			return nil, fmt.Errorf("save pending actions: %w", err)
		}
	}
	return m, nil
}

// Add registers an action and starts waiting for its device.
func (m *Manager) Add(req Request) (Action, error) {
	if req.Device == "" || req.DeviceID == "" {
		return Action{}, errors.New("device is required")
	}
	if req.Platform != "ios" && req.Platform != "android" {
		return Action{}, errors.New("platform must be ios or android")
	}
	if req.Platform == "android" && !inventory.StableAndroidID(req.DeviceID) {
		return Action{}, errors.New("a wireless adb endpoint is not a stable hardware id")
	}
	switch req.When {
	case "":
		req.When = WhenUsable
	case WhenConnected, WhenUsable:
	case WhenIdle:
		if req.Platform == "ios" {
			// Locked is not usable and unlocked counts as in use, so it
			// would wait out its whole TTL and expire.
			return Action{}, errors.New("when=idle cannot work on iOS: the device answers only while unlocked and does not say what is in front or when it was last touched, so spyder can never see the owner as away and the action would never fire. Say when=usable")
		}
	default:
		return Action{}, fmt.Errorf("when must be %s, %s or %s", WhenUsable, WhenIdle, WhenConnected)
	}
	if req.T3Thread == "" && req.WebhookURL == "" {
		return Action{}, errors.New("give t3_thread or webhook_url, so the outcome reaches someone")
	}
	if req.WebhookURL != "" {
		if err := validateWebhook(req.WebhookURL); err != nil {
			return Action{}, err
		}
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = DefaultTTL
	}
	if ttl < time.Second || ttl > MaxTTL {
		return Action{}, fmt.Errorf("ttl must be between 1s and %s", MaxTTL)
	}
	now := time.Now()
	r := record{Action: Action{
		ID: "pa-" + strings.ToLower(rand.Text()[:10]), Device: req.Device, DeviceID: req.DeviceID, Platform: req.Platform,
		When: req.When, Script: req.Script, Replayable: req.Replayable, Params: maps.Clone(req.Params), Note: req.Note, T3Thread: req.T3Thread,
		HasWebhook: req.WebhookURL != "", State: StateWaiting, CreatedAt: now, ExpiresAt: now.Add(ttl),
	}, WebhookURL: req.WebhookURL}
	m.mu.Lock()
	active := 0
	for _, x := range m.records {
		if x.Active() {
			active++
		}
	}
	if active >= maxActive {
		m.mu.Unlock()
		return Action{}, fmt.Errorf("too many pending actions (%d); cancel some first", maxActive)
	}
	// The action exists only once it is on disk: a failed write leaves
	// nothing behind for the jobs to pick up.
	m.records[r.ID] = r
	if err := m.saveLocked(); err != nil {
		delete(m.records, r.ID)
		m.mu.Unlock()
		return Action{}, fmt.Errorf("the action was not registered: saving it failed: %w", err)
	}
	m.mu.Unlock()
	m.poke()
	return r.Action, nil
}

// Mark records, durably, that a running action has reached a step of its
// plan. It fails when the action is not running or the store cannot be
// written; a caller that marks a step before taking it must then not
// take it.
func (m *Manager) Mark(id, step string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	if !ok || r.State != StateRunning {
		return fmt.Errorf("pending action %s is not running", id)
	}
	if slices.Contains(r.Steps, step) {
		return nil
	}
	old := r
	r.Steps = append(slices.Clone(r.Steps), step)
	m.records[id] = r
	if err := m.saveLocked(); err != nil {
		m.records[id] = old
		return fmt.Errorf("record step %q of %s: %w", step, id, err)
	}
	return nil
}

// List returns every action, newest first.
func (m *Manager) List() []Action {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Action, 0, len(m.records))
	for _, r := range m.records {
		out = append(out, r.Action)
	}
	slices.SortFunc(out, func(a, b Action) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out
}

// Cancel stops a waiting or running action. A script already running
// is interrupted; what it already did on the device stays done.
func (m *Manager) Cancel(id string) (Action, error) {
	m.mu.Lock()
	r, ok := m.records[id]
	if !ok {
		m.mu.Unlock()
		return Action{}, fmt.Errorf("no pending action %q", id)
	}
	if r.State == StateCancelled && m.unsaved {
		// An earlier cancel stopped the action but could not be saved,
		// so the file may still say it is active and a restart would run
		// it. Cancelling again is how the caller makes it stick.
		err := m.saveLocked()
		m.mu.Unlock()
		if err != nil {
			return r.Action, fmt.Errorf("%s is stopped, but the cancellation still cannot be saved (%w): it will start again if the daemon restarts first. Cancel it again", id, err)
		}
		return r.Action, nil
	}
	if !r.Active() {
		m.mu.Unlock()
		return r.Action, fmt.Errorf("pending action %s is already %s", id, r.State)
	}
	old := r
	now := time.Now()
	r.State, r.FinishedAt = StateCancelled, &now
	m.records[id] = r
	cancel := m.jobs[id]
	err := m.saveLocked()
	m.mu.Unlock()
	// The job is stopped either way: a cancel must not leave the script
	// running. When the write failed the file still says the action is
	// active, so a restart would start it again; say so plainly.
	if cancel != nil {
		cancel()
	}
	if err != nil {
		return r.Action, fmt.Errorf("%s is stopped now, but saving the cancellation failed (%w): it was %s on disk and will start again if the daemon restarts before a later save succeeds. Cancel it again", id, err, old.State)
	}
	return r.Action, nil
}

// Run starts a job per active action and keeps doing so for new ones
// until ctx ends. It returns once every job has stopped.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	m.mu.Lock()
	interrupted := m.interrupted
	m.interrupted = nil
	m.mu.Unlock()
	for _, id := range interrupted {
		wg.Go(func() { m.deliver(ctx, id) })
	}
	for {
		m.mu.Lock()
		for id, r := range m.records {
			if r.Active() && m.jobs[id] == nil {
				jobCtx, cancel := context.WithCancel(ctx)
				m.jobs[id] = cancel
				wg.Go(func() {
					defer cancel()
					m.job(jobCtx, ctx, id)
					m.mu.Lock()
					delete(m.jobs, id)
					m.mu.Unlock()
				})
			}
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		}
	}
}

func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// job waits for the device, runs the script once and reports. daemon is
// the daemon's context: when it ends, the action stays as it is for the
// next start instead of being marked failed here.
func (m *Manager) job(ctx, daemon context.Context, id string) {
	r, ok := m.get(id)
	if !ok || !r.Active() {
		return
	}
	if r.Platform == "android" && !inventory.StableAndroidID(r.DeviceID) {
		m.finish(daemon, id, StateFailed, "", "refused: a wireless adb endpoint is not a stable hardware id")
		return
	}
	expire := func(detail string) {
		why := "did not connect"
		switch r.When {
		case WhenUsable:
			why = "did not become usable"
		case WhenIdle:
			why = "did not become idle"
		}
		msg := fmt.Sprintf("%s %s before %s", r.Device, why, r.ExpiresAt.Format(time.RFC3339))
		if detail != "" {
			msg += " (last seen: " + detail + ")"
		}
		m.finish(daemon, id, StateExpired, "", msg)
	}
	for {
		waitCtx, cancel := context.WithDeadline(ctx, r.ExpiresAt)
		err := m.args.Wait(waitCtx, r.Platform, r.DeviceID)
		if err == nil && (r.When == WhenUsable || r.When == WhenIdle) {
			err = m.awaitReady(waitCtx, id, r)
		}
		if err == nil && r.When == WhenIdle {
			err = m.awaitIdle(waitCtx, id, r)
		}
		expired := errors.Is(waitCtx.Err(), context.DeadlineExceeded)
		cancel()
		if ctx.Err() != nil {
			return // cancelled, or the daemon is stopping
		}
		if expired {
			detail := ""
			if cur, ok := m.get(id); ok {
				detail = cur.Blocked
			}
			expire(detail)
			return
		}
		if err != nil {
			slog.Warn("pending action: device wait failed; retrying", "id", id, "device", r.Device, "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(waitRetry):
			}
			continue
		}

		m.mu.Lock()
		r, ok = m.records[id]
		if !ok || r.State != StateWaiting {
			m.mu.Unlock()
			return
		}
		if !time.Now().Before(r.ExpiresAt) {
			// Ready, but only as the deadline passed: it has expired.
			blocked := r.Blocked
			m.mu.Unlock()
			expire(blocked)
			return
		}
		waiting := r
		now := time.Now()
		r.State, r.StartedAt, r.Error = StateRunning, &now, ""
		r.Attempts++
		m.records[id] = r
		// The action runs only once the file says it is running. If it
		// ran on an unsaved "running", a daemon that stopped mid-run
		// would find it "waiting" on disk and run it again from the top.
		if err := m.saveLocked(); err != nil {
			m.records[id] = waiting
			r = waiting
			m.mu.Unlock()
			slog.Error("pending action: not run: its running state could not be saved; trying again", "id", id, "path", m.args.Path, "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(waitRetry):
			}
			continue
		}
		m.mu.Unlock()
		slog.Info("pending action: device ready; running", "id", id, "device", r.Device, "when", r.When)

		out, err := m.args.Run(ctx, r.Action)
		if daemon.Err() != nil {
			return // Open decides what an interrupted run becomes
		}
		if ctx.Err() != nil {
			return // cancelled: Cancel recorded it
		}
		var notYet *NotYet
		var late *Expired
		switch {
		case errors.As(err, &notYet):
			// Nothing was changed on the device: wait again.
			if !m.backToWaiting(id, notYet.Reason) {
				return
			}
			slog.Info("pending action: the device stopped being ready before the first change; waiting again", "id", id, "reason", notYet.Reason)
			select {
			case <-ctx.Done():
				return
			case <-time.After(readyPoll):
			}
			continue
		case errors.As(err, &late):
			m.backToWaiting(id, late.Reason)
			expire(late.Reason)
		case err != nil:
			m.finish(daemon, id, StateFailed, out, err.Error())
		default:
			m.finish(daemon, id, StateDone, out, "")
		}
		return
	}
}

// backToWaiting returns a running action to waiting, with why. It
// reports false when the action is no longer there to wait.
func (m *Manager) backToWaiting(id, reason string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	if !ok || r.State != StateRunning {
		return false
	}
	r.State, r.StartedAt, r.Blocked = StateWaiting, nil, reason
	m.records[id] = r
	m.persistLocked()
	return true
}

// awaitReady polls a connected device until it is usable, recording why
// it is not in the meantime. It returns an error when the device cannot
// be asked (it went away) or ctx ends.
func (m *Manager) awaitReady(ctx context.Context, id string, r record) error {
	for {
		probe := m.args.Ready
		if r.When == WhenIdle && r.Params["install"] != "" && m.args.Reachable != nil {
			probe = m.args.Reachable
		}
		ok, reason, err := probe(ctx, r.Platform, r.DeviceID)
		if err != nil {
			return fmt.Errorf("readiness: %w", err)
		}
		if ok {
			reason = ""
		}
		m.setBlocked(id, reason)
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readyPoll):
		}
	}
}

// awaitIdle polls a usable device until its owner is away, recording why
// not in the meantime. A device that cannot be asked sends the job back
// to waiting for the device.
func (m *Manager) awaitIdle(ctx context.Context, id string, r record) error {
	if m.args.Idle == nil {
		return nil
	}
	for {
		ok, reason, err := m.args.Idle(ctx, r.Action)
		if err != nil {
			m.setBlocked(id, "cannot tell whether the owner is away: "+err.Error())
			return fmt.Errorf("idle: %w", err)
		}
		if ok {
			reason = ""
		}
		m.setBlocked(id, reason)
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(idlePoll):
		}
	}
}

// setBlocked records why a waiting action has not fired, saving only
// when that changes.
func (m *Manager) setBlocked(id, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	if !ok || r.State != StateWaiting || r.Blocked == reason {
		return
	}
	if reason != "" {
		slog.Info("pending action: device connected but not usable", "id", id, "device", r.Device, "reason", reason)
	}
	r.Blocked = reason
	m.records[id] = r
	m.persistLocked()
}

func (m *Manager) get(id string) (record, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	return r, ok
}

// finish records a final state and delivers the report.
func (m *Manager) finish(ctx context.Context, id, state, out, errText string) {
	m.mu.Lock()
	r, ok := m.records[id]
	if !ok || !r.Active() {
		m.mu.Unlock()
		return
	}
	now := time.Now()
	r.State, r.FinishedAt, r.Output, r.Error = state, &now, truncate(out), truncate(errText)
	m.records[id] = r
	m.persistLocked()
	m.mu.Unlock()
	slog.Info("pending action finished", "id", id, "device", r.Device, "state", state, "error", errText)
	m.deliver(ctx, id)
}

// deliver reports a finished action, retrying a few times, and records
// whether the report got there.
func (m *Manager) deliver(ctx context.Context, id string) {
	r, ok := m.get(id)
	if !ok || r.Active() {
		return
	}
	var err error
deliver:
	for attempt := range reportAttempts {
		if err = m.args.Report(ctx, Report{Action: r.Action, WebhookURL: r.WebhookURL}); err == nil {
			break
		}
		slog.Warn("pending action: report failed", "id", id, "attempt", attempt+1, "error", err)
		if attempt == reportAttempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			break deliver
		case <-time.After(reportBackoff << attempt):
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok = m.records[id]
	if !ok {
		return
	}
	r.Reported = err == nil
	r.ReportError = ""
	if err != nil {
		r.ReportError = err.Error()
	}
	m.records[id] = r
	m.persistLocked()
}

func truncate(s string) string {
	if len(s) <= maxOutputBytes {
		return s
	}
	return s[:maxOutputBytes] + "\n… (truncated)"
}

// persistLocked saves a state change the job has already acted on. A
// failure is logged, not hidden; the next change tries again.
func (m *Manager) persistLocked() {
	if err := m.saveLocked(); err != nil {
		slog.Error("pending actions: saving the store failed; the state shown is newer than the file", "path", m.args.Path, "error", err)
	}
}

func (m *Manager) saveLocked() (err error) {
	defer func() { m.unsaved = err != nil }()
	b, err := json.MarshalIndent(m.records, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.args.Path), 0o700); err != nil {
		return err
	}
	tmp := m.args.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.args.Path)
}

// validateWebhook accepts HTTPS, or HTTP to a loopback host.
func validateWebhook(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("webhook_url must be an absolute URL")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if h := u.Hostname(); h == "localhost" || h == "127.0.0.1" || h == "::1" {
			return nil
		}
	}
	return errors.New("webhook_url must be HTTPS, or HTTP to a loopback host")
}
