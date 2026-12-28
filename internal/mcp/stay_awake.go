// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/stayawake"
)

// Stay-awake on lab Android devices (🎯T318).
//
// spyder owns "stay awake while plugged in" on lab phones. Every
// stayAwakeInterval it reads the setting on each managed, USB-attached
// device, several at a time; when something has cleared or narrowed it
// (a rig's `svc power stayon false` or `svc power stayon usb` at
// teardown), spyder writes the device's own value back, wakes the screen
// if the phone fell asleep but has not locked yet, and says who did it:
// an event, a log line, the device row's stay_awake block, and a desktop
// notification.
//
// When a lease ends, the device settles before anyone else gets it:
// spyder stops the apps the holder left running and restores stay-awake,
// then hands the device on (see settleDevice).
//
// A holder testing sleep reserves with allow_sleep: spyder leaves the
// setting alone for that lease and restores it when the lease ends.
//
// Managed devices are physical Android devices in the inventory that are
// not the owner's own (availability personal-daily, or tagged personal):
// spyder never touches the Fold's or any personal device's settings. An
// inventory attribute stay_awake: off opts a lab device out.

const (
	// stayAwakeInterval is the check cycle. A PIN phone that loses
	// stay-awake sleeps after its screen timeout (30 s on some lab
	// phones) and locks a few seconds later, so the cycle must be well
	// inside that.
	stayAwakeInterval = 5 * time.Second
	// stayAwakeParallel is how many devices one pass checks at once, so
	// a pass over the whole lab fits in the interval.
	stayAwakeParallel = 4
	// stayAwakeTimeout bounds one device's check.
	stayAwakeTimeout = 15 * time.Second
	// stayAwakeAttr is the inventory attribute that opts a device out.
	stayAwakeAttr = "stay_awake"
	stayAwakeOff  = "off"
	// stayAwakeBannerEvery limits desktop notifications per device; the
	// event and the log line are never limited.
	stayAwakeBannerEvery = 10 * time.Minute
	// stayAwakeBlameSlack allows for the device's clock being a little
	// off when no lease covers the clear exactly.
	stayAwakeBlameSlack = 30 * time.Second
	// stayAwakeBlameAfter is how long after a release a clear is still
	// put down to the holder who just released.
	stayAwakeBlameAfter = 5 * time.Minute
	// stayAwakeLeaseHistory is how many holds per device are remembered.
	stayAwakeLeaseHistory = 20
	// settleTTL bounds settling: cleanup that takes longer hands the
	// device over anyway.
	settleTTL = 90 * time.Second
)

// leaseSpan is one hold on a device, for blaming a clear on its holder.
type leaseSpan struct {
	owner    string
	from, to time.Time // to is zero while held
}

// stayAwakePassStats is the last pass's cadence, for the log and tests.
type stayAwakePassStats struct {
	Devices  int
	Duration time.Duration
	At       time.Time
}

type stayAwakeState struct {
	mu         sync.Mutex
	adb        stayawake.Adb
	banner     health.Notifier
	now        func() time.Time
	loc        *time.Location
	active     bool                         // a loop or test owns the devices; settle may touch them
	statePath  string                       // where wants persist; "" keeps them in memory
	wants      map[string]int               // serial → the device's own value
	by         map[string]*stayawake.Status // serial → status
	leases     map[string][]leaseSpan       // reservation device key → holds
	lastBanner map[string]time.Time
	lastPass   stayAwakePassStats
	settling   map[string]*sync.Mutex // device key → one settle at a time
}

// SetStayAwakeNotifier sets where spyder posts a desktop notification
// when it restores a device's stay-awake. The daemon passes the macOS
// notifier; nil posts none.
func (h *Handler) SetStayAwakeNotifier(n health.Notifier) {
	s := h.stayAwake()
	s.mu.Lock()
	s.banner = n
	s.mu.Unlock()
}

// SetStayAwakeStatePath makes the learned stay-awake values persistent,
// so a restarted daemon still knows each device's own value after rigs
// have pushed it out of Android's short settings history.
func (h *Handler) SetStayAwakeStatePath(path string) {
	s := h.stayAwake()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statePath = path
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("stay-awake: state unreadable", "path", path, "error", err)
		}
		return
	}
	var wants map[string]int
	if err := json.Unmarshal(data, &wants); err != nil {
		slog.Warn("stay-awake: state unparseable; relearning", "path", path, "error", err)
		return
	}
	for k, v := range wants {
		if v > 0 {
			s.wants[k] = v
		}
	}
}

// setWantLocked records serial's own value and persists it.
func (s *stayAwakeState) setWantLocked(serial string, v int) {
	if s.wants[serial] == v {
		return
	}
	s.wants[serial] = v
	if s.statePath == "" {
		return
	}
	data, err := json.MarshalIndent(s.wants, "", "  ")
	if err == nil {
		tmp := s.statePath + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, s.statePath)
		}
	}
	if err != nil {
		slog.Warn("stay-awake: state not saved", "path", s.statePath, "error", err)
	}
}

// StartStayAwake keeps stay-awake on managed devices until ctx ends.
func (h *Handler) StartStayAwake(ctx context.Context) {
	if h == nil {
		return
	}
	s := h.stayAwake()
	s.mu.Lock()
	s.active = true
	s.mu.Unlock()
	h.installLeaseHooks()
	slog.Info("stay-awake: holding stay_on_while_plugged_in on lab Android devices", "interval", stayAwakeInterval, "parallel", stayAwakeParallel)
	t := time.NewTicker(stayAwakeInterval)
	defer t.Stop()
	for {
		h.stayAwakePass(ctx, "")
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SetStayAwakeForTest installs the adb runner, clock and notifier without
// the loop and returns a function that runs one pass over all devices.
func (h *Handler) SetStayAwakeForTest(adb stayawake.Adb, now func() time.Time, banner health.Notifier) func(context.Context) {
	s := h.stayAwake()
	s.mu.Lock()
	s.adb, s.now, s.banner, s.loc, s.active = adb, now, banner, time.UTC, true
	s.mu.Unlock()
	h.installLeaseHooks()
	return func(ctx context.Context) { h.stayAwakePass(ctx, "") }
}

func (h *Handler) stayAwake() *stayAwakeState {
	h.stayAwakeOnce.Do(func() {
		h.stayAwakeSt = &stayAwakeState{
			adb:        runAdbLAN,
			now:        time.Now,
			loc:        time.Local,
			by:         map[string]*stayawake.Status{},
			wants:      map[string]int{},
			leases:     map[string][]leaseSpan{},
			lastBanner: map[string]time.Time{},
			settling:   map[string]*sync.Mutex{},
		}
	})
	return h.stayAwakeSt
}

// noteLeaseForStayAwake records holds for blame. It runs under the
// reservation store's lock: no store calls, no I/O.
func (h *Handler) noteLeaseForStayAwake(kind string, r reservations.Reservation) {
	if r.IsSettling() {
		return
	}
	s := h.stayAwake()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	spans := s.leases[r.Device]
	switch kind {
	case "acquired":
		spans = append(spans, leaseSpan{owner: r.Owner, from: now})
	case "released", "expired":
		for i := len(spans) - 1; i >= 0; i-- {
			if spans[i].owner == r.Owner && spans[i].to.IsZero() {
				spans[i].to = now
				break
			}
		}
	}
	if len(spans) > stayAwakeLeaseHistory {
		spans = spans[len(spans)-stayAwakeLeaseHistory:]
	}
	s.leases[r.Device] = spans
}

// stayAwakeManaged reports whether spyder holds stay-awake on serial.
func (h *Handler) stayAwakeManaged(serial string) bool {
	if h.inventory == nil {
		return false
	}
	e, ok := h.inventory.Lookup(serial)
	if !ok || e.Platform != "android" || e.AndroidSerial != serial {
		return false
	}
	if e.Personal() {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(e.Attrs[stayAwakeAttr]), stayAwakeOff)
}

// stayAwakePass checks every managed device, or only `only`, several at
// a time. It lists devices with one `adb devices`, not the full device
// census, so a pass over the lab fits in the interval.
func (h *Handler) stayAwakePass(ctx context.Context, only string) {
	s := h.stayAwake()
	s.mu.Lock()
	adb := s.adb
	s.mu.Unlock()
	start := time.Now()
	var serials []string
	if only != "" {
		serials = []string{only}
	} else {
		lctx, cancel := context.WithTimeout(ctx, stayAwakeTimeout)
		attached, err := stayawake.Attached(lctx, adb)
		cancel()
		if err != nil {
			slog.Debug("stay-awake: adb devices failed", "error", err)
			return
		}
		serials = attached
	}
	var managed []string
	for _, serial := range serials {
		if h.stayAwakeManaged(serial) {
			managed = append(managed, serial)
		}
	}
	sem := make(chan struct{}, stayAwakeParallel)
	var wg sync.WaitGroup
	for _, serial := range managed {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			dctx, cancel := context.WithTimeout(ctx, stayAwakeTimeout)
			defer cancel()
			h.stayAwakeCheck(dctx, serial)
		}()
	}
	wg.Wait()
	took := time.Since(start)
	s.mu.Lock()
	s.lastPass = stayAwakePassStats{Devices: len(managed), Duration: took, At: start}
	s.mu.Unlock()
	if only == "" && took > stayAwakeInterval {
		slog.Warn("stay-awake: a pass took longer than the cycle", "devices", len(managed), "took", took.Round(time.Millisecond), "interval", stayAwakeInterval)
	}
}

// allowSleepHolder returns the holder of a live allow_sleep lease on
// serial, or "".
func (h *Handler) allowSleepHolder(serial string) string {
	if h.reservations == nil {
		return ""
	}
	if r, ok := h.reservations.Get(h.canonicalDevice(serial)); ok && r.AllowSleep {
		return r.Owner
	}
	return ""
}

// stayAwakeCheck reads one device's setting and restores the device's
// own value when the setting no longer covers it (cleared, or narrowed by
// a rig's `svc power stayon usb`).
func (h *Handler) stayAwakeCheck(ctx context.Context, serial string) {
	h.stayAwakeEnsure(ctx, serial, false)
}

// stayAwakeReset is the settling step: it puts back exactly the device's
// own value, undoing a holder's widening as well as a clear, so nothing a
// holder set outlives its lease or is adopted as the device's own.
func (h *Handler) stayAwakeReset(ctx context.Context, serial string) {
	h.stayAwakeEnsure(ctx, serial, true)
}

func (h *Handler) stayAwakeEnsure(ctx context.Context, serial string, exact bool) {
	s := h.stayAwake()
	s.mu.Lock()
	adb, now, loc := s.adb, s.now(), s.loc
	st := s.by[serial]
	if st == nil {
		st = &stayawake.Status{Want: s.wants[serial]}
		s.by[serial] = st
	}
	st.CheckedAt = now
	s.mu.Unlock()

	if holder := h.allowSleepHolder(serial); holder != "" {
		// Paused for this lease: read, so the row shows the truth, but
		// change nothing.
		v, err := stayawake.Read(ctx, adb, serial)
		s.mu.Lock()
		st.PausedBy = holder
		if err == nil {
			st.Value = v
		}
		s.mu.Unlock()
		return
	}

	v, err := stayawake.Read(ctx, adb, serial)
	s.mu.Lock()
	st.PausedBy = ""
	if err != nil {
		st.Error = "read: " + err.Error()
		s.mu.Unlock()
		slog.Debug("stay-awake: setting unreadable", "device", serial, "error", err)
		return
	}
	st.Value = v
	want := s.wants[serial]
	if want != 0 && stayawake.Covers(v, want) && !(exact && v != want) {
		st.Error, st.Want = "", want
		s.mu.Unlock()
		if v != want && h.leaseHolder(serial) == "" {
			// Wider than spyder knew, with nobody holding the device:
			// the owner widened it. A holder's change is never adopted.
			s.mu.Lock()
			st.Want = v
			s.setWantLocked(serial, v)
			s.mu.Unlock()
		}
		return
	}
	s.mu.Unlock()

	// Not covered, or the first look at this device. Settings history
	// says when, by which package, it was cleared or narrowed, and, on a
	// first look, what the device's own value was before that.
	hist, herr := stayawake.History(ctx, adb, serial, now, loc)
	if herr != nil {
		slog.Debug("stay-awake: settings history unreadable", "device", serial, "error", herr)
	}
	if want == 0 {
		want = stayawake.OwnValue(v, hist)
		if want == 0 {
			want = stayawake.DefaultValue
		}
		s.mu.Lock()
		st.Want = want
		s.setWantLocked(serial, want)
		s.mu.Unlock()
		if stayawake.Covers(v, want) {
			return
		}
	}
	var clearedAt time.Time
	pkg := ""
	if c, ok := stayawake.LastClear(hist); ok {
		clearedAt, pkg = c.At, c.Package
	}
	werr := stayawake.Write(ctx, adb, serial, want)
	if werr == nil {
		if got, rerr := stayawake.Read(ctx, adb, serial); rerr != nil {
			werr = rerr
		} else if got != want {
			werr = fmt.Errorf("wrote %d, reads back %d", want, got)
		}
	}
	woke := false
	if werr == nil {
		if asleep, unlocked, aerr := stayawake.Asleep(ctx, adb, serial); aerr == nil && asleep && unlocked {
			woke = stayawake.Wake(ctx, adb, serial) == nil
		}
	}
	by := h.blameStayAwake(serial, clearedAt, pkg)

	s.mu.Lock()
	if werr != nil {
		st.Error = "restore: " + werr.Error()
	} else {
		st.Error = ""
		st.Value = want
		st.Restores++
		at := now
		st.LastRestoredAt = &at
		st.Woke = woke
	}
	if !clearedAt.IsZero() {
		at := clearedAt
		st.LastClearedAt = &at
	}
	st.LastClearedBy = by
	bannerDue := now.Sub(s.lastBanner[serial]) >= stayAwakeBannerEvery
	if bannerDue {
		s.lastBanner[serial] = now
	}
	banner := s.banner
	s.mu.Unlock()

	name := h.canonicalDevice(serial)
	what := "cleared"
	switch {
	case v != 0 && stayawake.Covers(v, want):
		what = fmt.Sprintf("left at %d (wider than its own value) at the end of a lease", v)
	case v != 0:
		what = fmt.Sprintf("narrowed to %d", v)
	}
	when := ""
	if !clearedAt.IsZero() {
		when = " at " + clearedAt.In(loc).Format("15:04:05")
	}
	data := map[string]string{
		"value": strconv.Itoa(want), "found": strconv.Itoa(v),
		"cleared_by": by, "woke": strconv.FormatBool(woke),
	}
	if !clearedAt.IsZero() {
		data["cleared_at"] = clearedAt.UTC().Format(time.RFC3339)
	}
	if werr != nil {
		data["error"] = werr.Error()
		slog.Error("stay-awake: could not restore", "device", name, "serial", serial, "found", v, "want", want, "cleared_by", by, "error", werr)
		h.publishNotification(notify.Event{Event: "power.stay_awake_failed", DeviceID: serial, Data: data})
		if banner != nil && bannerDue {
			_ = banner.Notify("spyder-stay-awake-"+serial, "spyder could not keep "+name+" awake",
				fmt.Sprintf("Stay-awake was %s%s by %s, and restoring %d failed: %v", what, when, by, want, werr))
		}
		return
	}
	slog.Warn("stay-awake: restored", "device", name, "serial", serial, "found", v, "value", want,
		"cleared_at", clearedAt, "cleared_by", by, "woke", woke)
	h.publishNotification(notify.Event{Event: "power.stay_awake_restored", DeviceID: serial, Data: data})
	if banner != nil && bannerDue {
		msg := fmt.Sprintf("Stay-awake %s%s by %s. Restored to %d.", what, when, by, want)
		if woke {
			msg += " Screen woken before it locked."
		}
		_ = banner.Notify("spyder-stay-awake-"+serial, "spyder kept "+name+" awake", msg)
	}
}

// leaseHolder returns the owner of a live lease or settling hold on serial.
func (h *Handler) leaseHolder(serial string) string {
	if h.reservations == nil {
		return ""
	}
	// Settling counts as held: the last holder's state is still being
	// cleaned up, and nothing it set may be taken for the owner's.
	if r, ok := h.reservations.Get(h.canonicalDevice(serial)); ok {
		return r.Owner
	}
	return ""
}

// blameStayAwake names who most likely cleared the setting at t: the
// holder whose lease covers t exactly; failing that, the nearest lease
// within stayAwakeBlameSlack (the device's clock may be a little off);
// failing that, a holder that released within stayAwakeBlameAfter
// before t.
func (h *Handler) blameStayAwake(serial string, t time.Time, pkg string) string {
	via := ""
	switch pkg {
	case "":
	case "android":
		via = " (via adb shell svc or settings; Android records the caller as package android)"
	default:
		via = " (Android records the caller as package " + pkg + ")"
	}
	if t.IsZero() {
		return "an unknown caller" + via + "; Android's settings history did not record when"
	}
	s := h.stayAwake()
	s.mu.Lock()
	leases := make(map[string][]leaseSpan, len(s.leases))
	for dev, spans := range s.leases {
		leases[dev] = append([]leaseSpan(nil), spans...)
	}
	now := s.now()
	s.mu.Unlock()

	var spans []leaseSpan
	for dev, sp := range leases {
		if h.deviceIDForRef(dev) == serial {
			spans = append(spans, sp...)
		}
	}
	exact, near, recent := "", "", ""
	nearBy := stayAwakeBlameSlack + time.Nanosecond
	var recentTo time.Time
	for _, sp := range spans {
		end := sp.to
		if end.IsZero() {
			end = now
		}
		if !t.Before(sp.from) && !t.After(end) {
			exact = sp.owner // later spans win: the latest lease covering t
			continue
		}
		// Distance from t to the span.
		d := sp.from.Sub(t)
		if t.After(end) {
			d = t.Sub(end)
		}
		if d <= stayAwakeBlameSlack && d < nearBy {
			near, nearBy = sp.owner, d
		}
		if !sp.to.IsZero() && t.After(sp.to) && t.Sub(sp.to) <= stayAwakeBlameAfter && sp.to.After(recentTo) {
			recent, recentTo = sp.owner, sp.to
		}
	}
	switch {
	case exact != "":
		return "reservation holder " + exact + via
	case near != "" && nearBy < time.Second:
		// Sub-second: the phone's clock and the Mac's disagree a little.
		return "reservation holder " + near + via
	case near != "":
		return "reservation holder " + near + " (within " + nearBy.Round(time.Second).String() + " of its lease)" + via
	case recent != "":
		return fmt.Sprintf("reservation holder %s, %s after releasing it%s", recent, t.Sub(recentTo).Round(time.Second), via)
	}
	return "a caller outside any reservation" + via
}

// stayAwakeStatusFor returns serial's stay-awake status, or nil when
// spyder does not manage it or has not checked it yet.
func (h *Handler) stayAwakeStatusFor(serial string) *stayawake.Status {
	s := h.stayAwake()
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.by[serial]
	if !ok {
		return nil
	}
	c := *st
	return &c
}

// settleDevice is the one place a holder's state on a device ends. A
// lease is not over until its cleanup is: while the device is settling,
// spyder stops the holder's recording, clears a network profile it
// applied, tears down its player forward, stops the apps it left
// running, and resets stay-awake to the device's own value. Only then
// does it end the settling hold and hand the device on. It returns notes
// for the release text (cleanup that failed).
//
// Settling is keyed to the lease that ended, as the store recorded it on
// the settling hold (EndedOwner), never to whoever asked: a duplicate
// release, or a release racing an expiry, cannot run the cleanup as the
// wrong owner and skip the real holder's recording and network profile.
// It is idempotent: only the first call for a settling hold does the
// work, and it ends only that hold (by its generation).
func (h *Handler) settleDevice(dev string) []string {
	if h.reservations == nil {
		return nil
	}
	s := h.stayAwake()
	key := h.canonicalDevice(dev)
	s.mu.Lock()
	m := s.settling[key]
	if m == nil {
		m = &sync.Mutex{}
		s.settling[key] = m
	}
	active := s.active
	s.mu.Unlock()
	m.Lock()
	defer m.Unlock()
	hold, ok := h.reservations.Get(dev)
	if !ok || !hold.IsSettling() {
		return nil // already settled (or never settling)
	}
	r := reservations.Reservation{Device: hold.Device, Owner: hold.EndedOwner}
	var notes []string
	canonical := h.canonicalDevice(r.Device)
	id := h.deviceIDForRef(r.Device)

	// Recording and network profile, both keyed by what the holder
	// called the device.
	h.mu.Lock()
	h.stopRecordingForOwner(canonical, r.Owner)
	type clear struct {
		ref     string
		adapter device.Adapter
		id      string
	}
	var clears []clear
	for ref, applied := range h.networkByDevice {
		if applied.owner != r.Owner || h.canonicalDevice(ref) != canonical {
			continue
		}
		delete(h.networkByDevice, ref)
		if adapter, _, rid, err := h.resolveAdapter(ref); err == nil {
			clears = append(clears, clear{ref, adapter, rid})
		}
	}
	h.mu.Unlock()
	for _, c := range clears {
		if err := c.adapter.ClearNetwork(c.id); err != nil {
			notes = append(notes, fmt.Sprintf("network clear failed: %v — clear manually if needed", err))
			slog.Warn("settle: network clear failed", "device", canonical, "owner", r.Owner, "error", err)
		}
	}

	// The player forward, keyed by platform id.
	h.playerForwards.cleanup(id)
	if canonical != id {
		h.playerForwards.cleanup(canonical)
	}

	// Only what was launched under the lease that ended.
	was := lease{Owner: hold.EndedOwner, Since: hold.EndedSince}
	var ended []launchedApp
	for _, app := range h.launched.candidates(id, h.launched.OnDevice(id)) {
		if app.entry.lease().is(was) {
			ended = append(ended, app)
		}
	}
	if len(ended) > 0 {
		// What it could not stop is logged, and the idle sweep has
		// whatever was left in use.
		_ = h.stopTracked(&stopArgs{ID: id, Apps: ended, Reason: "lease ended: " + r.Owner})
	}
	if active && h.stayAwakeManaged(id) {
		ctx, cancel := context.WithTimeout(context.Background(), stayAwakeTimeout)
		h.stayAwakeReset(ctx, id)
		cancel()
	}
	h.reservations.Settled(r.Device, hold.Gen)
	return notes
}

// installLeaseHooks turns on settling and attaches the reservation
// observers the queue and stay-awake need, once.
func (h *Handler) installLeaseHooks() {
	h.leaseHookOnce.Do(func() {
		if h.reservations == nil {
			return
		}
		h.reservations.EnableSettling(settleTTL)
		h.reservations.AddOnChange(func(kind string, r reservations.Reservation) {
			// Runs under the store lock: anything that touches the store
			// or a device goes on its own goroutine.
			h.noteLeaseForStayAwake(kind, r)
			switch kind {
			case "released", "expired":
				if !r.IsSettling() {
					h.resvQueue().NoteHold(r.Device, time.Since(r.CreatedAt))
					go h.settleDevice(r.Device)
				}
			case "settled":
				go h.serveQueue()
			}
		})
	})
}
