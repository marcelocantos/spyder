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

	"github.com/marcelocantos/spyder/internal/inventory"
)

const (
	// DefaultInterval is how often a usable device is re-checked for a
	// newer build. A check asks the device what it holds, but never
	// while a failed install of the same build is held (checkOrder).
	DefaultInterval = 30 * time.Second
	// DefaultVerifyEvery is how long an order that is up to date trusts
	// what the device last said, when nothing else suggests it changed.
	// Until then it asks the device nothing: a new build is noticed from
	// the build's own files, and a reconnect from the device's link.
	DefaultVerifyEvery = 3 * time.Hour
	maxOrders          = 64
	maxOutputBytes     = 2000
	// waitRetry spaces retries when the device wait itself fails.
	waitRetry = 5 * time.Second
	// reportAttempts and reportBackoff bound report delivery.
	reportAttempts = 5
	reportBackoff  = 2 * time.Second
)

// readyPoll spaces readiness probes while a connected device is still
// locked or booting. A variable so tests can shorten it.
var readyPoll = 3 * time.Second

// absentRefresh is how often a waiting device's reason is refreshed.
var absentRefresh = 30 * time.Second

// DefaultStarveAfter is how long an order may stay deferred on a device
// before spyder says so in a report: a session that never ends (an app
// stuck recording, a lease nobody releases) would otherwise hold every
// update back in silence. The report changes nothing: spyder never
// installs over confirmed audio use or a lease by itself.
const DefaultStarveAfter = 2 * time.Hour

// ReportStarved is the State of the Report sent when an order has been
// deferred on a device for StarveAfter. It is not a status state.
const ReportStarved = "starved"

// retryGap is the least time between two install attempts of the same
// build on the same device, so a device that bounces does not turn a
// failing install into a loop.
var retryGap = time.Minute

// Retry a hard failure at least once a day even if a provider reuses
// both identifiers, or an attachment probe stays unavailable.
const retryCeiling = 24 * time.Hour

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

// Source says how to find the latest build.
type Source struct {
	// Glob is an absolute pattern. The newest match by build time wins.
	Glob string `json:"glob,omitempty"`
	// Command is read only so that an order stored by an older daemon
	// still loads. It is never run and never accepted: a command source
	// let whoever could add an order run a host program with the daemon's
	// permissions. An order that has one finds no build and says why.
	Command string `json:"command,omitempty"`
}

// Status is what the last check of one device found.
type Status struct {
	State     string     `json:"state"`
	Observed  *Installed `json:"observed,omitempty"`
	Detail    string     `json:"detail,omitempty"`
	Build     string     `json:"build,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	// VerifiedAt is when the device itself last said what it holds. An
	// order that is up to date checks for a new build every interval but
	// asks the device only now and then, so this can be hours behind
	// CheckedAt.
	VerifiedAt  *time.Time `json:"verified_at,omitempty"`
	InstalledAt *time.Time `json:"installed_at,omitempty"`
	Installs    int        `json:"installs,omitempty"`
	Error       string     `json:"error,omitempty"`
	Reported    bool       `json:"reported,omitempty"`
	ReportError string     `json:"report_error,omitempty"`
	// DeferredSince is when the order's current run of deferrals on the
	// device began; StarveReported says the run has been reported.
	DeferredSince  *time.Time `json:"deferred_since,omitempty"`
	StarveReported bool       `json:"starve_reported,omitempty"`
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
	Failures   map[string]failure `json:"failures,omitempty"`
	WebhookURL string             `json:"webhook_url,omitempty"`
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
	// Prepare, when set, is work that must be durable before the order
	// can run (recording an adopted build). Add calls it with the order
	// as it will be registered, once the request is known to be
	// acceptable and before the order exists. An error registers
	// nothing. If the order is then not registered after all, Add calls
	// the undo it returned, so what Prepare did never outlives a failed
	// registration.
	Prepare func(Order) (undo func(), err error)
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
	Present     bool   `json:"present"`
	VersionCode string `json:"version_code,omitempty"`
	VersionName string `json:"version_name,omitempty"`
	APKSHA256   string `json:"apk_sha256,omitempty"`
	APKPath     string `json:"apk_path,omitempty"` // Android: which install this is
	// UpdatedAt is when the device last installed or updated the app;
	// zero when the platform cannot say (iOS).
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Ledger is what spyder last installed on a device.
type Ledger struct {
	VerifiedSHA256 string
	// VerifiedPath is the installed APK's path when VerifiedSHA256 was
	// read: another install has another path.
	VerifiedPath string
	InstalledAt  time.Time
	Fingerprint  string
	BuiltAt      time.Time
	// Incomplete says the app went on but its expansion files did not.
	Incomplete bool
}

// Skip is the error an install returns when, asked again under the
// device's gate immediately before replacing the app, the answer is no
// longer "install": the owner came back, the build changed, the device
// already holds it, or a lease appeared. It is not a failure and is not
// reported; State is the status the order shows (StateDeferred or
// StateUpToDate) and Reason says why.
type Skip struct {
	Observed  *Installed
	Confirmed bool
	State     string
	Reason    string
}

func (s *Skip) Error() string { return s.State + ": " + s.Reason }

// Deferred returns a Skip that leaves the install for a later check.
func Deferred(reason string) error { return &Skip{State: StateDeferred, Reason: reason} }

// Transient wraps an install failure that came from the connection to
// the device (a tunnel or session that timed out, a device that dropped
// off) rather than from the device refusing the build. Such a failure
// is retried while the device stays connected, on retrySchedule;
// other failures wait for a reconnect, a new build or retryCeiling.
type Transient struct{ Err error }

func (t *Transient) Error() string { return t.Err.Error() }
func (t *Transient) Unwrap() error { return t.Err }

// retrySchedule spaces the retries of a transient failure on one
// connection: the nth retry waits retrySchedule[n], the last entry
// repeating. A variable so tests can shorten it.
var retrySchedule = []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// ErrRemoved is what Confirm returns for an order that was removed after
// the check that started the install took its copy of it.
var ErrRemoved = errors.New("the standing order was removed")

// Confirm is handed to Install, which must call it under the device's
// gate, after any warning it sends the app and immediately before it
// replaces the app. It asks everything the check asked, again, against
// the device as it is now: that the order still exists, that the device
// still needs the build, and (when=idle) that the owner is still away.
// A nil error means go ahead; a *Skip or ErrRemoved means do not touch
// the device.
type Confirm func(ctx context.Context) error

// ErrNobodyTold is what Args.Report returns for a report that goes to
// nobody: the order's status says it, and does not say it was reported.
var ErrNobodyTold = errors.New("nobody is told of this")

// Report is delivered when an install succeeded or failed: to the order's
// webhook always, to its thread unless it succeeded. Nothing is reported for
// a no-op.
type Report struct {
	// RetryAt is when a failure of the connection is retried on the same
	// connection. Other failures wait for a reconnect, a newer build or
	// retryCeiling. A report states only the policy that applies.
	RetryAt    time.Time
	Order      Order
	Device     DeviceRef
	Build      Build
	State      string
	Output     string
	Error      string
	WebhookURL string
	// DeferredSince is, for ReportStarved, when the run began, and
	// Holding the state (StateDeferred or StateBlocked) that kept the
	// order back for it.
	DeferredSince time.Time
	Holding       string
}

// Args wires a Manager to the daemon.
type Args struct {
	// Connection is the provider's attachment generation, stable across
	// daemon restarts. Unknown falls back to the watcher epoch.
	Connection func(context.Context, string, string) string
	Path       string
	// Wait returns when the device is connected and authorised.
	Wait func(ctx context.Context, platform, id string) error
	// Absent, when set, says why a device that is not connected cannot
	// be reached over Wi-Fi either ("" when nothing is known), so the
	// order says more than "not connected" (🎯T322).
	Absent func(id string) string
	// Ready reports whether a connected device is usable, and if not why.
	Ready func(ctx context.Context, platform, id string) (ok bool, reason string, err error)
	// Resolve finds the latest build for the order.
	Resolve func(ctx context.Context, o Order) (Build, error)
	// Probe asks the device what it holds of the app.
	Probe func(ctx context.Context, d DeviceRef, bundleID string) (Installed, error)
	// Match checks an equal-version Android build by content. Only an
	// exact match returns a commit, run while removal is excluded. With
	// no commit and no error, unproven says why the device's app cannot
	// be shown to be this build (an expansion-file build, a split APK,
	// different bytes); the answer is the implementer's to remember, so
	// it is not asked of the device again until something changes.
	Match func(context.Context, DeviceRef, Build, *Installed) (commit func() error, unproven string, err error)
	// Last returns what spyder last installed of the app on the device.
	Last func(d DeviceRef, bundleID string) (Ledger, bool)
	// Busy returns a reason when something else is about to install the
	// app on the device (an active pending action), or "".
	Busy func(d DeviceRef, bundleID string) string
	// Sounding reports an owner app recording or playing on the device,
	// or "". Every order waits on it, when=usable included: replacing such
	// an app cuts off what the owner is saying or hearing. nil means none.
	Sounding func(ctx context.Context, d DeviceRef, bundleID string) string
	// Idle reports whether the owner is away from the device, and if not,
	// why. Orders with when=idle wait on it; nil means always away.
	Idle func(ctx context.Context, d DeviceRef, bundleID string) (ok bool, reason string, err error)
	// Install puts the build on the device, launching the app when the
	// order says so, and records what it installed in the ledger once
	// every part is on the device. It must call confirm as Confirm says,
	// and install the bytes b.Fingerprint names or return a *Skip.
	Install func(ctx context.Context, o Order, d DeviceRef, b Build, confirm Confirm) (string, error)
	// Report delivers the outcome.
	Report func(ctx context.Context, r Report) error
	// Link names the device's current attachment (the USB port, the
	// Wi-Fi transport, the network route) without asking the device, and
	// changes whenever the device reconnects. "" means it cannot tell. An
	// order that is up to date stops asking the device anything while
	// the link is the one it last verified; without Link it never does.
	Link func(ctx context.Context, platform, id string) string
	// VerifyEvery is how long an order trusts what it last learned from
	// the device while nothing else says it changed (DefaultVerifyEvery).
	VerifyEvery time.Duration
	// Interval overrides DefaultInterval (tests).
	Interval time.Duration
	// StarveAfter overrides DefaultStarveAfter (tests).
	StarveAfter time.Duration
}

type Manager struct {
	args    Args
	mu      sync.Mutex
	records map[string]record
	loops   map[string]context.CancelFunc // by device id
	changed chan struct{}                 // closed and replaced on any change
	// inflight holds the cancel of each order check that has reached the
	// install, by order and device, so removing the order stops it.
	inflight map[string]context.CancelFunc
	// paused counts Pause holds; checks do not start while it is > 0.
	paused int
	// settled remembers, by order and device, an "up to date" the device
	// itself confirmed, so later checks can leave the device alone.
	settled map[string]settled
}

// settled is what an order last learned from a device that held the
// newest build. It is valid while the build, spyder's record of what it
// installed, the device's attachment and the connection epoch are the
// same, and for VerifyEvery. Memory only: a restarted daemon asks once.
type settled struct {
	Fingerprint string
	Link        string
	Ledger      Ledger
	HasLedger   bool
	Epoch       int
	CreatedAt   time.Time
	At          time.Time
}

func settledKey(o Order, d DeviceRef) string { return o.ID + "\x00" + d.ID }

type failure struct {
	Fingerprint string
	Epoch       int    `json:"-"`
	Connection  string `json:"Connection,omitempty"`
	At          time.Time
	Status      Status
	Transient   bool
	RetryAt     time.Time
	Tries       int
}

// Pause stops new order checks until release is called, and fails
// while any check is under way (from resolving the build through the
// install), so host-wide work (restarting the adb server) never cuts
// one short. A check that meets the pause returns and runs next time.
func (m *Manager) Pause() (release func(), busy int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := len(m.inflight); n > 0 {
		return nil, n
	}
	m.paused++
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			m.paused--
			m.mu.Unlock()
		})
	}, 0
}

// Open loads the store.
func Open(args *Args) (*Manager, error) {
	m := &Manager{args: *args, records: map[string]record{}, loops: map[string]context.CancelFunc{}, changed: make(chan struct{}), inflight: map[string]context.CancelFunc{}, settled: map[string]settled{}}
	if m.args.VerifyEvery <= 0 {
		m.args.VerifyEvery = DefaultVerifyEvery
	}
	if m.args.Interval <= 0 {
		m.args.Interval = DefaultInterval
	}
	if m.args.StarveAfter <= 0 {
		m.args.StarveAfter = DefaultStarveAfter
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
		// The first ready observation after Open is not a reconnect.
		for id, f := range r.Failures {
			f.Epoch = 1
			r.Failures[id] = f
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

// prepare validates a request and builds its record. It does not look
// at the other orders.
func prepare(req Request) (record, error) {
	if !validBundleID(req.BundleID) {
		return record{}, errors.New("bundle_id is required (letters, digits, dots, dashes and underscores)")
	}
	if len(req.Devices) == 0 {
		return record{}, errors.New("name the devices explicitly; an order never matches devices by platform or pattern")
	}
	seen := map[string]bool{}
	for _, d := range req.Devices {
		if d.Alias == "" || d.ID == "" || (d.Platform != "ios" && d.Platform != "android") {
			return record{}, fmt.Errorf("device %q needs an alias, an id and a platform of ios or android", d.Alias)
		}
		if d.Platform == "android" && !inventory.StableAndroidID(d.ID) {
			return record{}, errors.New("a wireless adb endpoint is not a stable hardware id")
		}
		if seen[d.ID] {
			return record{}, fmt.Errorf("device %s is listed twice", d.Alias)
		}
		if d.Platform != req.Devices[0].Platform {
			return record{}, errors.New("one order covers one platform: an APK and an iOS build are different artifacts; make an order for each")
		}
		seen[d.ID] = true
	}
	if err := req.Source.validate(); err != nil {
		return record{}, err
	}
	ios := req.Devices[0].Platform == "ios"
	switch req.When {
	case "":
		if ios {
			return record{}, errors.New(iosIdleRefusal)
		}
		req.When = WhenIdle
	case WhenIdle:
		if ios {
			return record{}, errors.New(iosIdleRefusal)
		}
	case WhenUsable:
	default:
		return record{}, fmt.Errorf("when must be %s or %s", WhenIdle, WhenUsable)
	}
	if req.Warn != nil {
		w := *req.Warn
		if w.Action == "" || !warnAction.MatchString(w.Action) {
			return record{}, errors.New("warn.action must be a dotted action name such as com.example.app.ACTION_UPDATE_IMMINENT")
		}
		if w.Seconds < 0 || w.Seconds > MaxWarnSeconds {
			return record{}, fmt.Errorf("warn.seconds must be between 0 and %d", MaxWarnSeconds)
		}
		if w.Seconds == 0 {
			w.Seconds = DefaultWarnSeconds
		}
		req.Warn = &w
	}
	if req.T3Thread == "" && req.WebhookURL == "" {
		return record{}, errors.New("give t3_thread or webhook_url, so a failed install reaches someone")
	}
	if req.WebhookURL != "" {
		if err := validateWebhook(req.WebhookURL); err != nil {
			return record{}, err
		}
	}
	return record{Order: Order{
		ID: "so-" + strings.ToLower(rand.Text()[:8]), Name: req.Name, BundleID: req.BundleID, Devices: slices.Clone(req.Devices),
		Source: req.Source, Launch: req.Launch, Relaunch: req.Relaunch, Warn: req.Warn, When: req.When, T3Thread: req.T3Thread, HasWebhook: req.WebhookURL != "", CreatedAt: time.Now(),
		Status: map[string]Status{},
	}, WebhookURL: req.WebhookURL}, nil
}

// iosIdleRefusal is why an iOS order cannot wait for the owner to be
// away: an iPhone or iPad answers only while it is unlocked, and says
// neither what is in front nor when it was last touched, so "unlocked"
// is all spyder can see and it counts as in use. A locked device is not
// usable and an unlocked one is not idle, so such an order would never
// install anything.
const iosIdleRefusal = "when=idle cannot work on iOS: the device answers only while unlocked and does not say what is in front or when it was last touched, so spyder can never see the owner as away and the order would never install. Say when=usable (it installs as soon as the device is unlocked, under the owner's hands; pair it with relaunch)"

// conflictLocked says why r cannot join the orders already held.
func (m *Manager) conflictLocked(r record) error {
	if len(m.records) >= maxOrders {
		return fmt.Errorf("too many standing orders (%d); remove some first", maxOrders)
	}
	// Two orders for one app on one device would each want their own
	// build there and fight over it.
	for _, x := range m.records {
		if x.BundleID != r.BundleID {
			continue
		}
		for _, d := range r.Devices {
			if slices.ContainsFunc(x.Devices, func(y DeviceRef) bool { return y.ID == d.ID }) {
				return fmt.Errorf("%s already has order %s for %s; remove it first", d.Alias, x.ID, r.BundleID)
			}
		}
	}
	// One order per app per platform, and its device list is the whole
	// set: a later order cannot carry the app to another device of that
	// platform. Changing the set means removing the order first, a
	// deliberate act, so a demo or a stray order cannot put the owner's
	// app on a lab phone (🎯T315, the ASUS, 2026-12-13). Another platform's
	// order for the same app (the Fold's and Pippa's) is a separate order.
	for _, x := range m.records {
		if x.BundleID == r.BundleID && x.Devices[0].Platform == r.Devices[0].Platform {
			return fmt.Errorf("%s already has %s order %s, for %s; an app has one order per platform, so remove it first to change its devices", r.BundleID, r.Devices[0].Platform, x.ID, deviceAliases(x.Devices))
		}
	}
	return nil
}

// Add registers an order. The order becomes visible to the watchers only
// once it is on disk: a failed write leaves no order behind, and takes
// back what Prepare did. The Order returned is a copy; nothing the
// watchers do later reaches it.
func (m *Manager) Add(req Request) (Order, error) {
	r, err := prepare(req)
	if err != nil {
		return Order{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.conflictLocked(r); err != nil {
		return Order{}, err
	}
	undo := func() {}
	if req.Prepare != nil {
		u, err := req.Prepare(r.snapshot())
		if err != nil {
			return Order{}, fmt.Errorf("nothing registered: %w", err)
		}
		if u != nil {
			undo = u
		}
	}
	m.records[r.ID] = r
	if err := m.saveLocked(); err != nil {
		delete(m.records, r.ID)
		undo()
		return Order{}, fmt.Errorf("the order was not registered: saving it failed: %w", err)
	}
	m.pokeLocked()
	return r.snapshot(), nil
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

// Remove deletes an order and stops any install of it that is under way.
// What it already installed stays installed. The order is gone only once
// the store says so on disk: when the write fails the order stays, in
// memory and on disk alike, and the error says it was not removed, so it
// cannot come back unannounced after a restart.
func (m *Manager) Remove(id string) (Order, error) {
	m.mu.Lock()
	r, ok := m.records[id]
	if !ok {
		m.mu.Unlock()
		return Order{}, fmt.Errorf("no standing order %q", id)
	}
	delete(m.records, id)
	for key := range m.settled {
		if strings.HasPrefix(key, id+"\x00") {
			delete(m.settled, key)
		}
	}
	if err := m.saveLocked(); err != nil {
		m.records[id] = r
		m.mu.Unlock()
		return Order{}, fmt.Errorf("%s was not removed: saving the change failed: %w", id, err)
	}
	for key, cancel := range m.inflight {
		if strings.HasPrefix(key, id+"\x00") {
			cancel()
		}
	}
	out := r.snapshot()
	m.mu.Unlock()
	m.poke()
	return out, nil
}

// active reports whether the order a check copied is still registered.
func (m *Manager) active(o Order) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[o.ID]
	return ok && r.CreatedAt.Equal(o.CreatedAt)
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
//
// Whoever held the lease may have changed the app, so every order looks
// at its device again rather than trusting what it last learned.
func (m *Manager) Recheck() {
	m.mu.Lock()
	clear(m.settled)
	m.pokeLocked()
	m.mu.Unlock()
}

func (m *Manager) poke() {
	m.mu.Lock()
	m.pokeLocked()
	m.mu.Unlock()
}

func (m *Manager) pokeLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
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
		if err := m.waitConnected(ctx, d); err != nil {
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
			quiet := m.checkDevice(ctx, d, epoch)
			for {
				if !m.pause(ctx, m.args.Interval) {
					return
				}
				// Every order holds the newest build and the device is
				// where it was: there is nothing to ask it, and no
				// reason to wake it to find out.
				if !quiet || !m.stillQuiet(ctx, d, epoch) {
					break
				}
			}
			ok, _, err := m.args.Ready(ctx, d.Platform, d.ID)
			if err != nil || !ok {
				break // gone or locked again: wait for it to become usable
			}
		}
	}
}

// waitConnected waits for the device to connect, keeping its status
// saying why it cannot be reached meanwhile.
func (m *Manager) waitConnected(ctx context.Context, d DeviceRef) error {
	for {
		detail := "not connected"
		if m.args.Absent != nil {
			if why := m.args.Absent(d.ID); why != "" {
				detail = "not connected by USB, and Wi-Fi cannot be used: " + why
			}
		}
		m.setDevice(d, StateWaiting, detail)
		if m.args.Absent == nil {
			return m.args.Wait(ctx, d.Platform, d.ID)
		}
		wctx, cancel := context.WithTimeout(ctx, absentRefresh)
		err := m.args.Wait(wctx, d.Platform, d.ID)
		timedOut := wctx.Err() != nil && ctx.Err() == nil
		cancel()
		if !timedOut {
			return err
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

// checkDevice evaluates every order that names the device. It returns
// true when every one of them is up to date and may stay so unasked.
func (m *Manager) checkDevice(ctx context.Context, d DeviceRef, epoch int) (quiet bool) {
	m.mu.Lock()
	var orders []Order
	for _, r := range m.records {
		if slices.ContainsFunc(r.Devices, func(x DeviceRef) bool { return x.ID == d.ID }) {
			orders = append(orders, r.snapshot())
		}
	}
	m.mu.Unlock()
	slices.SortFunc(orders, func(a, b Order) int { return a.CreatedAt.Compare(b.CreatedAt) })
	quiet = len(orders) > 0
	for _, o := range orders {
		if ctx.Err() != nil {
			return false
		}
		if !m.checkOrder(ctx, o, d, epoch) {
			quiet = false
		}
	}
	return quiet
}

// stillQuiet says, without asking the device, whether every order that
// names it still holds the newest build as the device last confirmed it.
func (m *Manager) stillQuiet(ctx context.Context, d DeviceRef, epoch int) bool {
	m.mu.Lock()
	var orders []Order
	for _, r := range m.records {
		if slices.ContainsFunc(r.Devices, func(x DeviceRef) bool { return x.ID == d.ID }) {
			orders = append(orders, r.snapshot())
		}
	}
	m.mu.Unlock()
	if len(orders) == 0 {
		return false
	}
	for _, o := range orders {
		build, err := m.args.Resolve(ctx, o)
		if err != nil || !m.stillSettled(ctx, o, d, epoch, build) {
			return false
		}
		m.markChecked(o.ID, d)
	}
	return ctx.Err() == nil
}

// stillSettled says whether the device's last confirmation of this build
// still stands. It asks nothing of the device.
func (m *Manager) stillSettled(ctx context.Context, o Order, d DeviceRef, epoch int, build Build) bool {
	if m.args.Link == nil || build.Fingerprint == "" {
		return false
	}
	m.mu.Lock()
	s, ok := m.settled[settledKey(o, d)]
	r, registered := m.records[o.ID]
	_, failed := r.Failures[d.ID]
	m.mu.Unlock()
	if !ok || !registered || failed || !r.CreatedAt.Equal(s.CreatedAt) || s.Epoch != epoch ||
		s.Fingerprint != build.Fingerprint || time.Since(s.At) >= m.args.VerifyEvery {
		return false
	}
	if m.args.Busy(d, o.BundleID) != "" {
		return false
	}
	last, has := m.args.Last(d, o.BundleID)
	if has != s.HasLedger || last != s.Ledger {
		return false
	}
	link := m.args.Link(ctx, d.Platform, d.ID)
	return link != "" && link == s.Link
}

// settle records that the device confirmed it holds this build.
func (m *Manager) settle(ctx context.Context, o Order, d DeviceRef, epoch int, build Build) {
	if m.args.Link == nil || build.Fingerprint == "" {
		return
	}
	link := m.args.Link(ctx, d.Platform, d.ID)
	last, has := m.args.Last(d, o.BundleID)
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[o.ID]
	if _, failed := r.Failures[d.ID]; !ok || failed || link == "" || ctx.Err() != nil {
		return
	}
	m.settled[settledKey(o, d)] = settled{
		Fingerprint: build.Fingerprint, Link: link, Ledger: last, HasLedger: has,
		Epoch: epoch, CreatedAt: r.CreatedAt, At: time.Now(),
	}
}

func (m *Manager) unsettle(o Order, d DeviceRef) {
	m.mu.Lock()
	delete(m.settled, settledKey(o, d))
	m.mu.Unlock()
}

func (m *Manager) isSettled(o Order, d DeviceRef) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.settled[settledKey(o, d)]
	return ok
}

// sameVersionBlock is what an order says when the device holds the same
// version as the build, spyder cannot show it is this build, and nothing
// says the build is newer. It never waits in silence: it names what the
// owner can do, and reportStarving tells the order's thread if it lasts.
func sameVersionBlock(b Build, inst Installed, unproven, decided string) string {
	msg := "the device holds version " + quoteVersion(inst.VersionCode) + ", the same as this build, but spyder cannot show it is this build"
	if unproven != "" {
		msg += " (" + unproven + ")"
	}
	if decided != "" {
		msg += "; " + decided
	}
	return msg + ". Owner action: give the build a higher versionCode, or put it on the device yourself with install_app (spyder then records it). Spyder installs nothing over an app it cannot prove is not newer"
}

// Decide says whether the device needs the build. It never installs
// over an app it cannot prove is not newer, and there is no exception:
//
//   - not installed: install;
//   - the versions cannot be compared (Android versionCode, iOS
//     CFBundleVersion: whole numbers separated by dots, or the very same
//     text on both sides): no. Build times and spyder's own record say
//     which build spyder sent last, not what is on the device now, so
//     they never stand in for a version;
//   - a lower version: no. A higher one: yes.
//
// Only between two builds of the same version does the rest decide: an
// install of this very build that did not finish is finished; a build
// spyder's record names as the last it put there is left alone (which
// outranks the clocks: a device whose clock runs behind the host's would
// otherwise look out of date every check); then the build's time against
// the device's own install time (Android) or against the last build
// spyder installed (iOS, whose devices do not say when an app was
// installed).
func Decide(b Build, inst Installed, last *Ledger) (install bool, why string) {
	if !inst.Present {
		return true, "not installed"
	}
	cmp, comparable := compareVersions(b.VersionCode, inst.VersionCode)
	if !comparable {
		return false, "cannot tell whether the device's build is older: the versions cannot be compared (build " + quoteVersion(b.VersionCode) + ", device " + quoteVersion(inst.VersionCode) + "), and spyder never installs over an app it cannot prove is not newer. Give the build a version of whole numbers separated by dots"
	}
	if cmp != 0 {
		if cmp < 0 {
			return false, fmt.Sprintf("the device has version %s; this build is %s (never downgrades)", inst.VersionCode, b.VersionCode)
		}
		return true, fmt.Sprintf("version %s is newer than the installed %s", b.VersionCode, inst.VersionCode)
	}
	if last != nil && last.Fingerprint != "" && last.Fingerprint == b.Fingerprint {
		if last.Incomplete {
			return true, "the last install of this build did not finish"
		}
		return false, "the install record names this build"
	}
	if !inst.UpdatedAt.IsZero() {
		if b.BuiltAt.After(inst.UpdatedAt) {
			return true, "built after the device last installed the app"
		}
		return false, "the device installed the app after this build was made"
	}
	if last == nil {
		return true, "the same version as the device's and no record of what spyder put there"
	}
	if b.BuiltAt.After(last.BuiltAt) {
		return true, "built after the build last installed"
	}
	return false, "not newer than the build last installed"
}

func quoteVersion(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
}

// compareVersions orders two versions made of dot-separated whole
// numbers ("42", "1.4.2"). ok is false when either is missing or has
// anything else in it, unless they are the very same text.
func compareVersions(a, b string) (cmp int, ok bool) {
	pa, oka := versionParts(a)
	pb, okb := versionParts(b)
	if !oka || !okb {
		// The very same text on both sides is the same version, whatever
		// it is made of.
		a, b = strings.TrimSpace(a), strings.TrimSpace(b)
		return 0, a != "" && a == b
	}
	for i := range max(len(pa), len(pb)) {
		var x, y int64
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x < y {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

func versionParts(s string) ([]int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	var out []int64
	for part := range strings.SplitSeq(s, ".") {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil || n < 0 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// assess asks everything that decides an install, against the device as
// it is now: is the order still registered, does another installer have
// the app, what does the device hold, is the build newer, and (when=idle)
// is the owner away. checkOrder asks it to decide whether to start, and
// the install asks it again through Confirm under the device's gate,
// immediately before it replaces the app, so nothing that changed in
// between is acted on. A nil error means install; why says what for.
func (m *Manager) assess(ctx context.Context, o Order, d DeviceRef, build Build) (why string, err error) {
	if !m.active(o) {
		return "", ErrRemoved
	}
	if busy := m.args.Busy(d, o.BundleID); busy != "" {
		return "", Deferred(busy)
	}
	inst, err := m.args.Probe(ctx, d, o.BundleID)
	if err != nil {
		return "", fmt.Errorf("could not ask the device about %s: %w", o.BundleID, err)
	}
	var lp *Ledger
	if last, ok := m.args.Last(d, o.BundleID); ok {
		lp = &last
	}
	install, why := Decide(build, inst, lp)
	cmp, comparable := compareVersions(build.VersionCode, inst.VersionCode)
	confirmed := inst.Present && comparable && cmp < 0
	if d.Platform == "android" && m.args.Match != nil && inst.Present && comparable && cmp == 0 {
		recorded := lp != nil && lp.Fingerprint == build.Fingerprint && !lp.Incomplete
		m.mu.Lock()
		_, failed := m.records[o.ID].Failures[d.ID]
		m.mu.Unlock()
		if failed || !recorded || inst.UpdatedAt.After(lp.InstalledAt) || (lp.VerifiedSHA256 != "" && (!inst.UpdatedAt.Equal(lp.InstalledAt) || inst.APKPath != lp.VerifiedPath)) {
			commit, unproven, err := m.args.Match(ctx, d, build, &inst)
			if err != nil {
				return "", fmt.Errorf("verify installed APK: %w", err)
			}
			if commit != nil {
				m.mu.Lock()
				defer m.mu.Unlock()
				if r, ok := m.records[o.ID]; !ok || !r.CreatedAt.Equal(o.CreatedAt) || ctx.Err() != nil {
					return "", ErrRemoved
				}
				if err := commit(); err != nil {
					return "", err
				}
				return "", &Skip{State: StateUpToDate, Reason: "already on version " + build.VersionCode + ": the installed APK matches this build by SHA-256", Confirmed: true, Observed: &inst}
			}
			if !install {
				return "", &Skip{State: StateBlocked, Reason: sameVersionBlock(build, inst, unproven, why), Observed: &inst}
			}
		} else if lp.VerifiedSHA256 != "" {
			why = "the install record was verified by APK SHA-256"
		}
	}
	if !install {
		state := StateUpToDate
		if !comparable {
			state = StateBlocked
		}
		return "", &Skip{State: state, Reason: why, Confirmed: confirmed, Observed: &inst}
	}
	if o.When != WhenUsable && m.args.Idle != nil {
		ok, reason, err := m.args.Idle(ctx, d, o.BundleID)
		switch {
		case err != nil:
			return "", Deferred("cannot tell whether the owner is away: " + err.Error() + "; " + why)
		case !ok:
			return "", Deferred("waiting until the owner is away (" + reason + "); " + why)
		}
	}
	if !m.active(o) {
		return "", ErrRemoved
	}
	// Last: nothing slow comes between this answer and the install it
	// permits.
	if m.args.Sounding != nil {
		if sound := m.args.Sounding(ctx, d, o.BundleID); sound != "" {
			return "", Deferred("waiting until the app is clear to replace (" + sound + "); " + why)
		}
	}
	return why, nil
}

// checkOrder reports whether the order ended up to date on the device
// and able to stay so unasked (see checkDevice).
func (m *Manager) checkOrder(ctx context.Context, o Order, d DeviceRef, epoch int) (quiet bool) {
	defer func() { quiet = m.isSettled(o, d) }()
	if d.Platform == "android" && !inventory.StableAndroidID(d.ID) {
		m.setStatus(o.ID, d, Status{State: StateBlocked, Detail: "refused: a wireless adb endpoint is not a stable hardware id"})
		return false
	}
	// An order acts on the hardware ids it names and nothing else.
	if !slices.ContainsFunc(o.Devices, func(x DeviceRef) bool { return x.ID == d.ID && x.Platform == d.Platform }) {
		m.setStatus(o.ID, d, Status{State: StateFailed, Error: "refused: " + d.ID + " is not a device this order names"})
		return false
	}
	if d.Platform == "ios" && o.When != WhenUsable {
		// Stored before iOS idle orders were refused at registration.
		m.setStatus(o.ID, d, Status{State: StateBlocked, Detail: iosIdleRefusal + ". Remove this order and add it again"})
		return false
	}
	// Everything from here runs under a context that removing the order
	// cancels, so a removed order cannot go on to install from the copy
	// this check holds.
	key := o.ID + "\x00" + d.ID
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.mu.Lock()
	if _, ok := m.records[o.ID]; !ok || m.paused > 0 {
		m.mu.Unlock()
		return
	}
	m.inflight[key] = cancel
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.inflight, key)
		m.mu.Unlock()
	}()

	build, err := m.args.Resolve(ctx, o)
	if err != nil {
		m.unsettle(o, d)
		if ctx.Err() == nil {
			m.setStatus(o.ID, d, Status{State: StateNoBuild, Detail: err.Error()})
		}
		return
	}
	if m.stillSettled(ctx, o, d, epoch, build) {
		// The device held this build when it was last asked and has not
		// reconnected since. Nothing says that changed, so do not wake it.
		m.markChecked(o.ID, d)
		return
	}
	m.unsettle(o, d)
	m.mu.Lock()
	f, failedBefore := m.records[o.ID].Failures[d.ID]
	m.mu.Unlock()
	same := f.Epoch == epoch
	var connection string
	if m.args.Connection != nil && failedBefore {
		connection = m.args.Connection(ctx, d.Platform, d.ID)
		// Without two positive readings, use the watcher’s reconnect epoch.
		if connection != "" && f.Connection != "" {
			// A pre-upgrade record only had the attachment number.
			// A newly available server PID alone cannot prove that it
			// changed. Preserve the epoch fallback for matching numbers.
			legacy := strings.HasPrefix(f.Connection, "transport_id:") || strings.HasPrefix(f.Connection, "usb:")
			if !legacy || !strings.HasSuffix(connection, ":"+f.Connection) {
				same = f.Connection == connection
			}
		}
	}
	elapsed := time.Since(f.At)
	held := same || elapsed < retryGap
	if failedBefore && f.Transient && same {
		// A failure of the connection, not of the build: retried on this
		// connection once its time comes.
		held = time.Now().Before(f.RetryAt)
	}
	holdInstall := failedBefore && f.Fingerprint == build.Fingerprint && held && elapsed < retryCeiling
	// skipped records an answer that is not "install". It returns false
	// for an answer that is an error to report.
	skipped := func(err error) bool {
		var skip *Skip
		switch {
		case ctx.Err() != nil, errors.Is(err, ErrRemoved):
		case errors.As(err, &skip):
			if skip.Confirmed && failedBefore {
				m.mu.Lock()
				delete(m.records[o.ID].Failures, d.ID)
				m.mu.Unlock()
			}
			m.setStatus(o.ID, d, Status{State: skip.State, Detail: skip.Reason, Build: build.Path, Observed: skip.Observed})
			if skip.State == StateUpToDate && skip.Observed != nil {
				m.settle(ctx, o, d, epoch, build)
			}
			if skip.State == StateDeferred || skip.State == StateBlocked {
				m.reportStarving(ctx, o, d, build, skip.Reason)
			}
		default:
			return false
		}
		return true
	}
	if holdInstall {
		// Held until reconnect or the safety ceiling. The order shows what
		// failed for as long as that holds, even if something in between
		// (a build directory that could not be read for a moment) put
		// another status there. A held order makes no trip to the device:
		// not for the package, not for a hash. Whatever the device holds
		// is looked at when the hold ends, and an install is confirmed
		// against the device again before it replaces anything.
		m.showFailure(o.ID, d, f.Status)
		return
	}
	why, err := m.assess(ctx, o, d, build)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		if !skipped(err) {
			m.setStatus(o.ID, d, Status{State: StateWaiting, Detail: err.Error(), Build: build.Path})
		}
		return
	}
	m.setStatus(o.ID, d, Status{State: StateInstall, Detail: why, Build: build.Path})
	slog.Info("standing order: installing", "order", o.ID, "device", d.Alias, "build", build.Path, "why", why)
	if m.args.Connection != nil && connection == "" {
		connection = m.args.Connection(ctx, d.Platform, d.ID)
	}
	out, err := m.args.Install(ctx, o, d, build, func(ctx context.Context) error {
		_, err := m.assess(ctx, o, d, build)
		return err
	})
	if err != nil && skipped(err) {
		slog.Info("standing order: not installed after all", "order", o.ID, "device", d.Alias, "reason", err)
		return
	}
	if ctx.Err() != nil {
		return
	}
	now := time.Now()
	rep := Report{Order: o, Device: d, Build: build, Output: truncate(out)}
	st := Status{Detail: why, Build: build.Path}
	repeat := false
	if err != nil {
		st.State, st.Error = StateFailed, truncate(err.Error())
		rep.State, rep.Error = StateFailed, st.Error
		f := failure{Fingerprint: build.Fingerprint, Epoch: epoch, At: now, Tries: 1, Connection: connection}
		st.Detail = "Waiting for a reconnect, a newer build or the 24-hour retry."
		var transient *Transient
		if errors.As(err, &transient) {
			m.mu.Lock()
			if prev, ok := m.records[o.ID].Failures[d.ID]; ok && prev.Transient && same && prev.Fingerprint == build.Fingerprint {
				f.Tries = prev.Tries + 1
				repeat = true // reported the first time; the status says the rest
			}
			m.mu.Unlock()
			f.Transient = true
			f.RetryAt = now.Add(retrySchedule[min(f.Tries-1, len(retrySchedule)-1)])
			st.Detail = fmt.Sprintf("failed, retrying at %s (try %d; the connection to the device failed, not the build)", f.RetryAt.Format("15:04"), f.Tries+1)
			rep.RetryAt = f.RetryAt
		}
		f.Status = st
		m.mu.Lock()
		if r, ok := m.records[o.ID]; ok {
			if r.Failures == nil {
				r.Failures = make(map[string]failure)
			}
			r.Failures[d.ID] = f
			m.records[o.ID] = r
			m.persistLocked()
		}
		m.mu.Unlock()
		slog.Warn("standing order: install failed", "order", o.ID, "device", d.Alias, "error", err, "transient", f.Transient, "retry_at", f.RetryAt)
	} else {
		st.State, st.InstalledAt = StateInstalled, &now
		rep.State = StateInstalled
		m.mu.Lock()
		delete(m.records[o.ID].Failures, d.ID)
		m.mu.Unlock()
	}
	m.setStatus(o.ID, d, st)
	if !repeat {
		m.deliver(ctx, o.ID, d, rep)
	}
	return false
}

// reportStarving reports, once per run of one state, an order that has
// been deferred or blocked on the device for StarveAfter, with what holds
// it back. A blocked order's reason names what the owner can do. It
// installs nothing: what it reports is for the owner to judge.
func (m *Manager) reportStarving(ctx context.Context, o Order, d DeviceRef, build Build, reason string) {
	m.mu.Lock()
	r, ok := m.records[o.ID]
	if !ok {
		m.mu.Unlock()
		return
	}
	st := r.Status[d.Alias]
	if (st.State != StateDeferred && st.State != StateBlocked) || st.DeferredSince == nil || st.StarveReported || time.Since(*st.DeferredSince) < m.args.StarveAfter {
		m.mu.Unlock()
		return
	}
	since := *st.DeferredSince
	st.StarveReported = true
	r.Status[d.Alias] = st
	m.records[o.ID] = r
	m.persistLocked()
	m.mu.Unlock()
	slog.Warn("standing order: deferred for a long time", "order", o.ID, "device", d.Alias, "since", since, "reason", reason)
	m.deliver(ctx, o.ID, d, Report{Order: o, Device: d, Build: build, State: ReportStarved, Holding: st.State, Error: truncate(reason), DeferredSince: since})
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
		if errors.Is(err, ErrNobodyTold) {
			return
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
	m.persistLocked()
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
	if st.Build == "" && (st.State == StateWaiting || st.State == StateBlocked) {
		st.Build = old.Build
	}
	if st.State != StateInstalled {
		st.InstalledAt = old.InstalledAt
	}
	st.Installs = old.Installs
	if st.State == StateInstalled {
		st.Installs++
	}
	// Only an answer from the device moves verified_at.
	st.VerifiedAt = old.VerifiedAt
	if st.Observed != nil {
		verified := time.Now()
		st.VerifiedAt = &verified
	}
	// A failure stays visible until something else happens to the build.
	if (st.State == StateWaiting || st.State == StateBlocked) && old.State == StateFailed {
		now := time.Now()
		old.CheckedAt = &now
		// A block found after the hold ended says what the owner can do;
		// the failure's own "waiting for a reconnect..." no longer holds.
		changed := st.State == StateBlocked && st.Detail != "" && old.Detail != st.Detail
		if changed {
			old.Detail = st.Detail
		}
		r.Status[d.Alias] = old
		if changed {
			m.records[id] = r
			m.persistLocked()
		}
		return
	}
	if st.State != StateFailed && st.State != StateInstalled && !(old.State == StateFailed && st.State == StateUpToDate) {
		st.Reported, st.ReportError = old.Reported, old.ReportError
	}
	// A run of deferrals, or of a block, keeps the time it began;
	// anything else ends it.
	if st.State == StateDeferred || st.State == StateBlocked {
		st.DeferredSince, st.StarveReported = old.DeferredSince, old.StarveReported
		if old.State != st.State || st.DeferredSince == nil {
			now := time.Now()
			st.DeferredSince, st.StarveReported = &now, false
		}
	}
	event := st.State == StateInstalled || st.State == StateFailed || st.State == StateInstall
	now := time.Now()
	st.CheckedAt = &now
	r.Status[d.Alias] = st
	m.records[id] = r
	// checked_at advances on every check, so a stuck order shows as a
	// stale time; only a visible change rewrites the store.
	sameObservation := old.Observed == st.Observed || old.Observed != nil && st.Observed != nil && *old.Observed == *st.Observed
	if !event && sameObservation && old.State == st.State && old.Detail == st.Detail && old.Build == st.Build && old.Error == st.Error {
		return
	}
	m.persistLocked()
}

// showFailure puts a remembered failure back as the device's status when
// something else has replaced it, and advances checked_at. What was
// recorded about the report's delivery is kept.
func (m *Manager) showFailure(id string, d DeviceRef, failed Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	if !ok {
		return
	}
	now := time.Now()
	cur, had := r.Status[d.Alias]
	if had && cur.State == StateFailed && cur.Error == failed.Error && cur.Build == failed.Build {
		cur.CheckedAt = &now
		r.Status[d.Alias] = cur
		return
	}
	failed.CheckedAt = &now
	failed.Installs, failed.InstalledAt = cur.Installs, cur.InstalledAt
	failed.Reported, failed.ReportError = cur.Reported, cur.ReportError
	if r.Status == nil {
		r.Status = map[string]Status{}
	}
	r.Status[d.Alias] = failed
	m.records[id] = r
	m.persistLocked()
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

func deviceAliases(ds []DeviceRef) string {
	names := make([]string, len(ds))
	for i, d := range ds {
		names[i] = d.Alias
	}
	return strings.Join(names, ", ")
}

func truncate(s string) string {
	if len(s) <= maxOutputBytes {
		return s
	}
	return s[:maxOutputBytes] + "\n… (truncated)"
}

// persistLocked saves a status change. A failure is logged, not hidden:
// the status stays right in memory and the next change tries again.
func (m *Manager) persistLocked() {
	if err := m.saveLocked(); err != nil {
		slog.Error("standing orders: saving the store failed; the status shown is newer than the file", "path", m.args.Path, "error", err)
	}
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
	case s.Command != "":
		return errors.New("command sources are not accepted: they ran a host program with the daemon's permissions for whoever could add an order. Give a glob; a build script can write its output where the glob finds it")
	case s.Glob == "":
		return errors.New("say how to find the latest build: a glob")
	case !filepath.IsAbs(s.Glob):
		return errors.New("glob must be an absolute path pattern")
	case slices.Contains(strings.Split(s.Glob, "/"), ".."):
		return errors.New("glob must not contain '..'")
	}
	if _, err := filepath.Match(s.Glob, ""); err != nil {
		return fmt.Errorf("bad glob: %w", err)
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
