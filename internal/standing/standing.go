// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package standing holds standing orders (🎯T315): durable rules of the
// form "keep this app at its latest build on these devices". Where a
// pending action runs once, a standing order is checked every time one
// of its devices becomes usable, and again while the device stays
// usable, so the owner never has to plug in twice for a new build.
//
// An order names its devices explicitly. There is no platform-wide or
// pattern targeting: a device that is not on an order's list is never
// touched by that order.
//
// The package owns the record, the per-device watch loop and the
// decision whether to install. Finding the latest build, asking the
// device what it holds, installing and reporting are supplied by the
// caller.
package standing

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultInterval is how often a usable device is re-checked for a
	// newer build. A check is a stat of the build directory, not a trip
	// to the device, unless the build changed.
	DefaultInterval = 30 * time.Second
	maxOrders       = 64
	maxOutputBytes  = 2000
	// waitRetry spaces retries when the device wait itself fails.
	waitRetry = 5 * time.Second
	// reportAttempts and reportBackoff bound report delivery.
	reportAttempts = 5
	reportBackoff  = 2 * time.Second
)

// readyPoll spaces readiness probes while a connected device is still
// locked or booting. A variable so tests can shorten it.
var readyPoll = 3 * time.Second

// retryGap is the least time between two install attempts of the same
// build on the same device, so a device that bounces does not turn a
// failing install into a loop.
var retryGap = time.Minute

// What an install waits for. An order installs only when the owner is
// away from the device unless it says otherwise.
const (
	WhenIdle   = "idle"   // usable and the owner is away (the default)
	WhenUsable = "usable" // usable; installs even under the owner's hands
)

// Device states shown by `order list`.
const (
	StateWaiting   = "waiting for the device"
	StateBlocked   = "blocked"
	StateUpToDate  = "up to date"
	StateDeferred  = "deferred"
	StateInstalled = "installed"
	StateFailed    = "failed"
	StateNoBuild   = "no build found"
	StateInstall   = "installing"
)

// DeviceRef names one device an order covers.
type DeviceRef struct {
	Alias    string `json:"alias"`
	Platform string `json:"platform"`
	ID       string `json:"id"`
}

// Warn names the warning an install sends a running app before it
// replaces it. On Android it is an explicit broadcast of Action to the
// app's own package; spyder then waits Seconds for the app to act on it.
type Warn struct {
	Action  string  `json:"action"`
	Seconds float64 `json:"seconds,omitempty"`
}

const (
	// DefaultWarnSeconds is how long an install waits after the warning.
	DefaultWarnSeconds = 1.5
	// MaxWarnSeconds bounds the wait a per-order setting may ask for.
	MaxWarnSeconds = 10
)

var warnAction = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z0-9_]+)+$`)

// Source says how to find the latest build. Exactly one field is set.
type Source struct {
	// Glob is an absolute pattern. The newest match by build time wins.
	Glob string `json:"glob,omitempty"`
	// Command is an absolute executable and its arguments, run without a
	// shell; the last line it prints is the path of the build.
	Command string `json:"command,omitempty"`
}

// Status is what the last check of one device found.
type Status struct {
	State       string     `json:"state"`
	Detail      string     `json:"detail,omitempty"`
	Build       string     `json:"build,omitempty"`
	CheckedAt   *time.Time `json:"checked_at,omitempty"`
	InstalledAt *time.Time `json:"installed_at,omitempty"`
	Installs    int        `json:"installs,omitempty"`
	Error       string     `json:"error,omitempty"`
	Reported    bool       `json:"reported,omitempty"`
	ReportError string     `json:"report_error,omitempty"`
}

// Order is one standing order as listed. It omits the webhook URL, a
// bearer credential.
type Order struct {
	ID       string      `json:"id"`
	Name     string      `json:"name,omitempty"`
	BundleID string      `json:"bundle_id"`
	Devices  []DeviceRef `json:"devices"`
	Source   Source      `json:"source"`
	Launch   bool        `json:"launch"`
	// Relaunch opens the app again after an install that replaced it
	// while it was in front, so the owner lands back in it on the new
	// build.
	Relaunch bool `json:"relaunch,omitempty"`
	// Warn, when set, tells a running app it is about to be replaced.
	Warn *Warn `json:"warn,omitempty"`
	// When is WhenIdle (the default) or WhenUsable.
	When       string            `json:"when"`
	T3Thread   string            `json:"t3_thread,omitempty"`
	HasWebhook bool              `json:"has_webhook,omitempty"`
	CreatedAt  time.Time         `json:"created_at"`
	Status     map[string]Status `json:"status,omitempty"` // by device alias
}

type record struct {
	Order
	WebhookURL string `json:"webhook_url,omitempty"`
}

// Request registers an order. Devices are resolved by the caller.
type Request struct {
	Name       string
	BundleID   string
	Devices    []DeviceRef
	Source     Source
	Launch     bool
	Relaunch   bool
	Warn       *Warn
	When       string
	T3Thread   string
	WebhookURL string
}

// Build is the latest artifact an order's source found.
type Build struct {
	Path        string
	BundleID    string
	VersionCode string
	// BuiltAt is when the build was produced: the newest modification
	// time of its files.
	BuiltAt     time.Time
	Fingerprint string
}

// Installed is what a device reports about the app.
type Installed struct {
	Present     bool
	VersionCode string
	// UpdatedAt is when the device last installed or updated the app;
	// zero when the platform cannot say (iOS).
	UpdatedAt time.Time
}

// Ledger is what spyder last installed on a device.
type Ledger struct {
	Fingerprint string
	BuiltAt     time.Time
}

// Report is delivered to the order's thread and/or webhook when an
// install succeeded or failed. Nothing is reported for a no-op.
type Report struct {
	Order      Order
	Device     DeviceRef
	Build      Build
	State      string
	Output     string
	Error      string
	WebhookURL string
}

// Args wires a Manager to the daemon.
type Args struct {
	Path string
	// Wait returns when the device is connected and authorised.
	Wait func(ctx context.Context, platform, id string) error
	// Ready reports whether a connected device is usable, and if not why.
	Ready func(ctx context.Context, platform, id string) (ok bool, reason string, err error)
	// Resolve finds the latest build for the order.
	Resolve func(ctx context.Context, o Order) (Build, error)
	// Probe asks the device what it holds of the app.
	Probe func(ctx context.Context, d DeviceRef, bundleID string) (Installed, error)
	// Last returns what spyder last installed of the app on the device.
	Last func(d DeviceRef, bundleID string) (Ledger, bool)
	// Busy returns a reason when something else is about to install the
	// app on the device (an active pending action), or "".
	Busy func(d DeviceRef, bundleID string) string
	// Idle reports whether the owner is away from the device, and if not,
	// why. Orders with when=idle wait on it; nil means always away.
	Idle func(ctx context.Context, d DeviceRef, bundleID string) (ok bool, reason string, err error)
	// Install puts the build on the device, launching the app when the
	// order says so, and records what it installed in the ledger.
	Install func(ctx context.Context, o Order, d DeviceRef, b Build) (string, error)
	// Report delivers the outcome.
	Report func(ctx context.Context, r Report) error
	// Interval overrides DefaultInterval (tests).
	Interval time.Duration
}

type Manager struct {
	args    Args
	mu      sync.Mutex
	records map[string]record
	loops   map[string]context.CancelFunc // by device id
	changed chan struct{}                 // closed and replaced on any change
	// failed remembers, per order and device, the build whose install
	// failed, the connection it failed on and when. It is memory only:
	// a daemon restart counts as a new connect.
	failed map[string]failure
}

type failure struct {
	fingerprint string
	epoch       int
	at          time.Time
}

// Open loads the store.
func Open(args *Args) (*Manager, error) {
	m := &Manager{args: *args, records: map[string]record{}, loops: map[string]context.CancelFunc{}, changed: make(chan struct{}), failed: map[string]failure{}}
	if m.args.Interval <= 0 {
		m.args.Interval = DefaultInterval
	}
	b, err := os.ReadFile(args.Path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &m.records); err != nil {
		return nil, fmt.Errorf("decode standing orders: %w", err)
	}
	if m.records == nil {
		m.records = map[string]record{}
	}
	for id, r := range m.records {
		if id != r.ID || r.BundleID == "" || len(r.Devices) == 0 {
			return nil, fmt.Errorf("invalid standing order %q", id)
		}
		// Whatever was in flight when the daemon stopped is not now.
		for alias, st := range r.Status {
			if st.State == StateInstall {
				st.State, st.Detail = StateWaiting, "the daemon restarted during the install; it is checked again on connect"
				r.Status[alias] = st
			}
		}
	}
	return m, nil
}

// Add registers an order.
func (m *Manager) Add(req Request) (Order, error) {
	if !validBundleID(req.BundleID) {
		return Order{}, errors.New("bundle_id is required (letters, digits, dots, dashes and underscores)")
	}
	if len(req.Devices) == 0 {
		return Order{}, errors.New("name the devices explicitly; an order never matches devices by platform or pattern")
	}
	seen := map[string]bool{}
	for _, d := range req.Devices {
		if d.Alias == "" || d.ID == "" || (d.Platform != "ios" && d.Platform != "android") {
			return Order{}, fmt.Errorf("device %q needs an alias, an id and a platform of ios or android", d.Alias)
		}
		if seen[d.ID] {
			return Order{}, fmt.Errorf("device %s is listed twice", d.Alias)
		}
		if d.Platform != req.Devices[0].Platform {
			return Order{}, errors.New("one order covers one platform: an APK and an iOS build are different artifacts; make an order for each")
		}
		seen[d.ID] = true
	}
	if err := req.Source.validate(); err != nil {
		return Order{}, err
	}
	switch req.When {
	case "":
		req.When = WhenIdle
	case WhenIdle, WhenUsable:
	default:
		return Order{}, fmt.Errorf("when must be %s or %s", WhenIdle, WhenUsable)
	}
	if req.Warn != nil {
		w := *req.Warn
		if w.Action == "" || !warnAction.MatchString(w.Action) {
			return Order{}, errors.New("warn.action must be a dotted action name such as com.example.app.ACTION_UPDATE_IMMINENT")
		}
		if w.Seconds < 0 || w.Seconds > MaxWarnSeconds {
			return Order{}, fmt.Errorf("warn.seconds must be between 0 and %d", MaxWarnSeconds)
		}
		if w.Seconds == 0 {
			w.Seconds = DefaultWarnSeconds
		}
		req.Warn = &w
	}
	if req.T3Thread == "" && req.WebhookURL == "" {
		return Order{}, errors.New("give t3_thread or webhook_url, so a failed install reaches someone")
	}
	if req.WebhookURL != "" {
		if err := validateWebhook(req.WebhookURL); err != nil {
			return Order{}, err
		}
	}
	now := time.Now()
	r := record{Order: Order{
		ID: "so-" + strings.ToLower(rand.Text()[:8]), Name: req.Name, BundleID: req.BundleID, Devices: slices.Clone(req.Devices),
		Source: req.Source, Launch: req.Launch, Relaunch: req.Relaunch, Warn: req.Warn, When: req.When, T3Thread: req.T3Thread, HasWebhook: req.WebhookURL != "", CreatedAt: now,
		Status: map[string]Status{},
	}, WebhookURL: req.WebhookURL}
	m.mu.Lock()
	if len(m.records) >= maxOrders {
		m.mu.Unlock()
		return Order{}, fmt.Errorf("too many standing orders (%d); remove some first", maxOrders)
	}
	// Two orders for one app on one device would each want their own
	// build there and fight over it.
	for _, x := range m.records {
		if x.BundleID != r.BundleID {
			continue
		}
		for _, d := range r.Devices {
			if slices.ContainsFunc(x.Devices, func(y DeviceRef) bool { return y.ID == d.ID }) {
				m.mu.Unlock()
				return Order{}, fmt.Errorf("%s already has order %s for %s; remove it first", d.Alias, x.ID, r.BundleID)
			}
		}
	}
	// An app's devices belong to the orders that already name it: a later
	// order may not carry the app to a device none of them covers. Moving
	// the app to another device means removing its orders first, a
	// deliberate act, so a demo or a stray order cannot put the owner's
	// app on a lab phone (🎯T315, the ASUS, 2026-12-13).
	var covered []string
	var owners []string
	for _, x := range m.records {
		if x.BundleID == r.BundleID {
			owners = append(owners, x.ID)
			for _, y := range x.Devices {
				if !slices.Contains(covered, y.Alias) {
					covered = append(covered, y.Alias)
				}
			}
		}
	}
	if len(owners) > 0 {
		for _, d := range r.Devices {
			if !slices.Contains(covered, d.Alias) {
				m.mu.Unlock()
				slices.Sort(covered)
				return Order{}, fmt.Errorf("%s is kept on %s by %s; it is not carried to %s unless those orders are removed first", r.BundleID, strings.Join(covered, ", "), strings.Join(owners, ", "), d.Alias)
			}
		}
	}
	m.records[r.ID] = r
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return Order{}, err
	}
	m.poke()
	return r.Order, nil
}

// List returns every order, oldest first.
func (m *Manager) List() []Order {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Order, 0, len(m.records))
	for _, r := range m.records {
		out = append(out, r.snapshot())
	}
	slices.SortFunc(out, func(a, b Order) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// Remove deletes an order. What it already installed stays installed.
func (m *Manager) Remove(id string) (Order, error) {
	m.mu.Lock()
	r, ok := m.records[id]
	if !ok {
		m.mu.Unlock()
		return Order{}, fmt.Errorf("no standing order %q", id)
	}
	delete(m.records, id)
	err := m.saveLocked()
	m.mu.Unlock()
	m.poke()
	return r.snapshot(), err
}

func (r record) snapshot() Order {
	o := r.Order
	o.Devices = slices.Clone(o.Devices)
	o.Status = make(map[string]Status, len(r.Status))
	for k, v := range r.Status {
		o.Status[k] = v
	}
	return o
}

// Run keeps one watch loop per device that any order names, and stops
// the loop of a device no order names, until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		m.mu.Lock()
		want := map[string]DeviceRef{}
		for _, r := range m.records {
			for _, d := range r.Devices {
				want[d.ID] = d
			}
		}
		for id, cancel := range m.loops {
			if _, ok := want[id]; !ok {
				cancel()
				delete(m.loops, id)
			}
		}
		for id, d := range want {
			if m.loops[id] == nil {
				loopCtx, cancel := context.WithCancel(ctx)
				m.loops[id] = cancel
				wg.Go(func() {
					defer cancel()
					m.deviceLoop(loopCtx, d)
				})
			}
		}
		ch := m.changed
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ch:
		}
	}
}

// Recheck makes every device loop check its orders now, instead of at
// the end of its interval. The daemon calls it when something that can
// satisfy a deferred order happens: a lease on a device ends.
func (m *Manager) Recheck() { m.poke() }

func (m *Manager) poke() {
	m.mu.Lock()
	close(m.changed)
	m.changed = make(chan struct{})
	m.mu.Unlock()
}

func (m *Manager) changeChan() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changed
}

// pause waits d, or until ctx ends or an order changes. It returns
// false when ctx ended.
func (m *Manager) pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
	case <-m.changeChan():
	}
	return true
}

// deviceLoop watches one device: wait until it is connected and usable,
// check its orders, then re-check on an interval for as long as it
// stays usable. Each time the device becomes usable again is a new
// connection (an epoch) that retries a failed install.
func (m *Manager) deviceLoop(ctx context.Context, d DeviceRef) {
	epoch := 0
	for ctx.Err() == nil {
		m.setDevice(d, StateWaiting, "not connected")
		if err := m.args.Wait(ctx, d.Platform, d.ID); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("standing order: device wait failed; retrying", "device", d.Alias, "error", err)
			if !m.pause(ctx, waitRetry) {
				return
			}
			continue
		}
		if !m.awaitUsable(ctx, d) {
			if ctx.Err() != nil {
				return
			}
			if !m.pause(ctx, waitRetry) {
				return
			}
			continue
		}
		epoch++
		slog.Info("standing order: device usable; checking", "device", d.Alias, "epoch", epoch)
		for ctx.Err() == nil {
			m.checkDevice(ctx, d, epoch)
			if !m.pause(ctx, m.args.Interval) {
				return
			}
			ok, _, err := m.args.Ready(ctx, d.Platform, d.ID)
			if err != nil || !ok {
				break // gone or locked again: wait for it to become usable
			}
		}
	}
}

// awaitUsable polls a connected device until it is usable, recording why
// not. It returns false when the device cannot be asked or ctx ends.
func (m *Manager) awaitUsable(ctx context.Context, d DeviceRef) bool {
	for {
		ok, reason, err := m.args.Ready(ctx, d.Platform, d.ID)
		if err != nil {
			return false
		}
		if ok {
			return true
		}
		m.setDevice(d, StateBlocked, reason)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(readyPoll):
		}
	}
}

// checkDevice evaluates every order that names the device.
func (m *Manager) checkDevice(ctx context.Context, d DeviceRef, epoch int) {
	m.mu.Lock()
	var orders []Order
	for _, r := range m.records {
		if slices.ContainsFunc(r.Devices, func(x DeviceRef) bool { return x.ID == d.ID }) {
			orders = append(orders, r.snapshot())
		}
	}
	m.mu.Unlock()
	slices.SortFunc(orders, func(a, b Order) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, o := range orders {
		if ctx.Err() != nil {
			return
		}
		m.checkOrder(ctx, o, d, epoch)
	}
}

// Decide says whether the device needs the build. It never says yes to
// an older build: ordering is by versionCode where both sides have one
// and differ, then by build time against the device's own install time
// (Android) or against the last build spyder installed (iOS, whose
// devices do not say when an app was installed).
func Decide(b Build, inst Installed, last *Ledger) (install bool, why string) {
	if !inst.Present {
		return true, "not installed"
	}
	bv, bok := parseVersion(b.VersionCode)
	iv, iok := parseVersion(inst.VersionCode)
	if bok && iok && bv != iv {
		if bv < iv {
			return false, fmt.Sprintf("the device has versionCode %d; this build is %d (never downgrades)", iv, bv)
		}
		return true, fmt.Sprintf("versionCode %d is newer than the installed %d", bv, iv)
	}
	if !inst.UpdatedAt.IsZero() {
		if b.BuiltAt.After(inst.UpdatedAt) {
			return true, "built after the device last installed the app"
		}
		return false, "the device installed the app after this build was made"
	}
	if last == nil {
		return true, "no record of what is on the device"
	}
	if b.BuiltAt.After(last.BuiltAt) {
		return true, "built after the build last installed"
	}
	return false, "not newer than the build last installed"
}

func parseVersion(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n, err == nil
}

func (m *Manager) checkOrder(ctx context.Context, o Order, d DeviceRef, epoch int) {
	// An order acts on the hardware ids it names and nothing else.
	if !slices.ContainsFunc(o.Devices, func(x DeviceRef) bool { return x.ID == d.ID && x.Platform == d.Platform }) {
		m.setStatus(o.ID, d, Status{State: StateFailed, Error: "refused: " + d.ID + " is not a device this order names"})
		return
	}
	key := o.ID + "\x00" + d.ID
	build, err := m.args.Resolve(ctx, o)
	if err != nil {
		if ctx.Err() == nil {
			m.setStatus(o.ID, d, Status{State: StateNoBuild, Detail: err.Error()})
		}
		return
	}
	if busy := m.args.Busy(d, o.BundleID); busy != "" {
		m.setStatus(o.ID, d, Status{State: StateDeferred, Detail: busy, Build: build.Path})
		return
	}
	last, haveLast := m.args.Last(d, o.BundleID)
	if haveLast && last.Fingerprint == build.Fingerprint {
		m.setStatus(o.ID, d, Status{State: StateUpToDate, Detail: "spyder installed this build", Build: build.Path})
		return
	}
	m.mu.Lock()
	f, failedBefore := m.failed[key]
	m.mu.Unlock()
	if failedBefore && f.fingerprint == build.Fingerprint && (f.epoch == epoch || time.Since(f.at) < retryGap) {
		m.markChecked(o.ID, d)
		return // the status already says what failed; retried on the next connect
	}
	inst, err := m.args.Probe(ctx, d, o.BundleID)
	if err != nil {
		if ctx.Err() == nil {
			m.setStatus(o.ID, d, Status{State: StateWaiting, Detail: "could not ask the device about " + o.BundleID + ": " + err.Error(), Build: build.Path})
		}
		return
	}
	var lp *Ledger
	if haveLast {
		lp = &last
	}
	install, why := Decide(build, inst, lp)
	if !install {
		m.setStatus(o.ID, d, Status{State: StateUpToDate, Detail: why, Build: build.Path})
		return
	}
	if o.When != WhenUsable && m.args.Idle != nil {
		ok, reason, err := m.args.Idle(ctx, d, o.BundleID)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			m.setStatus(o.ID, d, Status{State: StateDeferred, Detail: "cannot tell whether the owner is away: " + err.Error() + "; " + why, Build: build.Path})
			return
		case !ok:
			m.setStatus(o.ID, d, Status{State: StateDeferred, Detail: "waiting until the owner is away (" + reason + "); " + why, Build: build.Path})
			return
		}
	}
	m.setStatus(o.ID, d, Status{State: StateInstall, Detail: why, Build: build.Path})
	slog.Info("standing order: installing", "order", o.ID, "device", d.Alias, "build", build.Path, "why", why)
	out, err := m.args.Install(ctx, o, d, build)
	if ctx.Err() != nil {
		return
	}
	now := time.Now()
	rep := Report{Order: o, Device: d, Build: build, Output: truncate(out)}
	st := Status{Detail: why, Build: build.Path}
	if err != nil {
		st.State, st.Error = StateFailed, truncate(err.Error())
		rep.State, rep.Error = StateFailed, st.Error
		m.mu.Lock()
		m.failed[key] = failure{fingerprint: build.Fingerprint, epoch: epoch, at: now}
		m.mu.Unlock()
		slog.Warn("standing order: install failed", "order", o.ID, "device", d.Alias, "error", err)
	} else {
		st.State, st.InstalledAt = StateInstalled, &now
		rep.State = StateInstalled
		m.mu.Lock()
		delete(m.failed, key)
		m.mu.Unlock()
	}
	m.setStatus(o.ID, d, st)
	m.deliver(ctx, o.ID, d, rep)
}

// deliver reports an outcome with retries and records whether it got there.
func (m *Manager) deliver(ctx context.Context, id string, d DeviceRef, rep Report) {
	m.mu.Lock()
	rep.WebhookURL = m.records[id].WebhookURL
	m.mu.Unlock()
	var err error
	for attempt := range reportAttempts {
		if err = m.args.Report(ctx, rep); err == nil {
			break
		}
		slog.Warn("standing order: report failed", "order", id, "attempt", attempt+1, "error", err)
		if attempt == reportAttempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(reportBackoff << attempt):
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	if !ok {
		return
	}
	st := r.Status[d.Alias]
	st.Reported, st.ReportError = err == nil, ""
	if err != nil {
		st.ReportError = err.Error()
	}
	r.Status[d.Alias] = st
	m.records[id] = r
	_ = m.saveLocked()
}

// setDevice records one state for every order naming the device.
func (m *Manager) setDevice(d DeviceRef, state, detail string) {
	m.mu.Lock()
	ids := []string{}
	for id, r := range m.records {
		if slices.ContainsFunc(r.Devices, func(x DeviceRef) bool { return x.ID == d.ID }) {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.setStatus(id, d, Status{State: state, Detail: detail})
	}
}

// setStatus records the outcome of a check. Every check advances
// checked_at; one that changes nothing else does not rewrite the store,
// and what an earlier install or failure said survives a later "up to
// date".
func (m *Manager) setStatus(id string, d DeviceRef, st Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	if !ok {
		return
	}
	if r.Status == nil {
		r.Status = map[string]Status{}
	}
	old := r.Status[d.Alias]
	if st.State == StateWaiting || st.State == StateBlocked {
		st.Build = old.Build
	}
	if st.State != StateInstalled {
		st.InstalledAt = old.InstalledAt
	}
	st.Installs = old.Installs
	if st.State == StateInstalled {
		st.Installs++
	}
	// A failure stays visible until something else happens to the build.
	if (st.State == StateWaiting || st.State == StateBlocked) && old.State == StateFailed {
		now := time.Now()
		old.CheckedAt = &now
		r.Status[d.Alias] = old
		return
	}
	if st.State != StateFailed && st.State != StateInstalled {
		st.Reported, st.ReportError = old.Reported, old.ReportError
	}
	event := st.State == StateInstalled || st.State == StateFailed || st.State == StateInstall
	now := time.Now()
	st.CheckedAt = &now
	r.Status[d.Alias] = st
	m.records[id] = r
	// checked_at advances on every check, so a stuck order shows as a
	// stale time; only a visible change rewrites the store.
	if !event && old.State == st.State && old.Detail == st.Detail && old.Build == st.Build && old.Error == st.Error {
		return
	}
	_ = m.saveLocked()
}

// markChecked advances checked_at for a check that left the status as it was.
func (m *Manager) markChecked(id string, d DeviceRef) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.records[id]; ok {
		if st, ok := r.Status[d.Alias]; ok {
			now := time.Now()
			st.CheckedAt = &now
			r.Status[d.Alias] = st
		}
	}
}

func truncate(s string) string {
	if len(s) <= maxOutputBytes {
		return s
	}
	return s[:maxOutputBytes] + "\n… (truncated)"
}

func (m *Manager) saveLocked() error {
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

func (s Source) validate() error {
	switch {
	case s.Glob != "" && s.Command != "":
		return errors.New("give a glob or a command, not both")
	case s.Glob == "" && s.Command == "":
		return errors.New("say how to find the latest build: a glob or a command")
	case s.Glob != "":
		if !filepath.IsAbs(s.Glob) {
			return errors.New("glob must be an absolute path pattern")
		}
		if slices.Contains(strings.Split(s.Glob, "/"), "..") {
			return errors.New("glob must not contain '..'")
		}
		if _, err := filepath.Match(s.Glob, ""); err != nil {
			return fmt.Errorf("bad glob: %w", err)
		}
	default:
		fields := strings.Fields(s.Command)
		if len(fields) == 0 || !filepath.IsAbs(fields[0]) {
			return errors.New("command must start with an absolute executable path (it runs without a shell)")
		}
	}
	return nil
}

func validBundleID(s string) bool {
	if s == "" || len(s) > 255 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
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
