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

	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/stayawake"
)

// Stay-awake on lab Android devices (🎯T318).
//
// spyder owns "stay awake while plugged in" on lab phones. Every
// stayAwakeInterval it reads the setting on each managed, USB-attached
// device; when something has cleared it (a rig's `svc power stayon
// false` at teardown), spyder writes it back, wakes the screen if the
// phone fell asleep but has not locked yet, and says who cleared it: an
// event, a log line, the device row's stay_awake block, and a desktop
// notification. A reservation's release or expiry checks that device at
// once, so a holder's teardown is undone before the next holder starts.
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
	// stayAwakeTimeout bounds one device's check.
	stayAwakeTimeout = 15 * time.Second
	// stayAwakeAttr is the inventory attribute that opts a device out.
	stayAwakeAttr = "stay_awake"
	stayAwakeOff  = "off"
	// stayAwakeBannerEvery limits desktop notifications per device; the
	// event and the log line are never limited.
	stayAwakeBannerEvery = 10 * time.Minute
	// stayAwakeBlameSlack allows for the device's clock and the clear
	// landing just after the holder released.
	stayAwakeBlameSlack = 30 * time.Second
	// stayAwakeBlameAfter is how long after a release a clear is still
	// put down to the holder who just released.
	stayAwakeBlameAfter = 5 * time.Minute
	// stayAwakeLeaseHistory is how many holds per device are remembered.
	stayAwakeLeaseHistory = 20
)

// leaseSpan is one hold on a device, for blaming a clear on its holder.
type leaseSpan struct {
	owner    string
	from, to time.Time // to is zero while held
}

type stayAwakeState struct {
	adb    stayawake.Adb
	banner health.Notifier
	now    func() time.Time
	loc    *time.Location
	kick   chan string

	mu         sync.Mutex
	statePath  string                       // where wants persist; "" keeps them in memory
	wants      map[string]int               // serial → the device's own value, learned
	by         map[string]*stayawake.Status // serial → status
	leases     map[string][]leaseSpan       // reservation device key → holds
	lastBanner map[string]time.Time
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

// setWantLocked records serial's learned value and persists it.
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
	h.installLeaseHooks()
	slog.Info("stay-awake: holding stay_on_while_plugged_in on lab Android devices", "interval", stayAwakeInterval)
	t := time.NewTicker(stayAwakeInterval)
	defer t.Stop()
	for {
		h.stayAwakePass(ctx, "")
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case ref := <-s.kick:
			h.stayAwakePass(ctx, h.deviceIDForRef(ref))
		}
	}
}

// SetStayAwakeForTest installs the adb runner, clock and notifier without
// the loop and returns a function that runs one pass over all devices.
func (h *Handler) SetStayAwakeForTest(adb stayawake.Adb, now func() time.Time, banner health.Notifier) func(context.Context) {
	s := h.stayAwake()
	s.mu.Lock()
	s.adb, s.now, s.banner, s.loc = adb, now, banner, time.UTC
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
			kick:       make(chan string, 16),
			by:         map[string]*stayawake.Status{},
			wants:      map[string]int{},
			leases:     map[string][]leaseSpan{},
			lastBanner: map[string]time.Time{},
		}
	})
	return h.stayAwakeSt
}

// kickStayAwake asks for an immediate check of one device. It never
// blocks: a full queue means a pass is coming anyway.
func (h *Handler) kickStayAwake(ref string) {
	select {
	case h.stayAwake().kick <- ref:
	default:
	}
}

// noteLeaseForStayAwake records holds for blame. It runs under the
// reservation store's lock: no store calls, no I/O.
func (h *Handler) noteLeaseForStayAwake(kind string, r reservations.Reservation) {
	s := h.stayAwake()
	now := s.now()
	s.mu.Lock()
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
	s.mu.Unlock()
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
	if e.Attrs["availability"] == personalDaily || containsString(e.Tags, "personal") {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(e.Attrs[stayAwakeAttr]), stayAwakeOff)
}

// stayAwakePass checks every managed device, or only `only`.
func (h *Handler) stayAwakePass(ctx context.Context, only string) {
	for _, d := range h.lanTargets(only) {
		if !h.stayAwakeManaged(d.UUID) {
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, stayAwakeTimeout)
		h.stayAwakeCheck(dctx, d.UUID)
		cancel()
	}
}

// stayAwakeCheck reads one device's setting and restores it when it no
// longer covers the device's own value (cleared, or narrowed by a rig's
// `svc power stayon usb`).
func (h *Handler) stayAwakeCheck(ctx context.Context, serial string) {
	s := h.stayAwake()
	s.mu.Lock()
	adb, now, loc := s.adb, s.now(), s.loc
	s.mu.Unlock()
	v, err := stayawake.Read(ctx, adb, serial)
	s.mu.Lock()
	st := s.by[serial]
	if st == nil {
		st = &stayawake.Status{Want: s.wants[serial]}
		s.by[serial] = st
	}
	st.CheckedAt = now
	if err != nil {
		st.Error = "read: " + err.Error()
		s.mu.Unlock()
		slog.Debug("stay-awake: setting unreadable", "device", serial, "error", err)
		return
	}
	st.Value = v
	want := st.Want
	if want != 0 && stayawake.Covers(v, want) {
		st.Error = ""
		if v != want { // wider than spyder knew: the owner widened it
			st.Want = v
			s.setWantLocked(serial, v)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	// Not covered, or the first look at this device. Settings history
	// says what the owner's value was, and when, by which package, it
	// was cleared or narrowed.
	hist, herr := stayawake.History(ctx, adb, serial, now, loc)
	if herr != nil {
		slog.Debug("stay-awake: settings history unreadable", "device", serial, "error", herr)
	}
	learned := stayawake.Learn(want, v, hist)
	if learned == 0 {
		learned = stayawake.DefaultValue
	}
	if stayawake.Covers(v, learned) {
		// First look, and the device already has its widest value.
		s.mu.Lock()
		st.Want, st.Error = learned, ""
		s.setWantLocked(serial, learned)
		s.mu.Unlock()
		return
	}
	var clearedAt time.Time
	pkg := ""
	if c, ok := stayawake.LastClear(hist); ok {
		clearedAt, pkg = c.At, c.Package
	}
	werr := stayawake.Write(ctx, adb, serial, learned)
	if werr == nil {
		if got, rerr := stayawake.Read(ctx, adb, serial); rerr != nil {
			werr = rerr
		} else if got != learned {
			werr = fmt.Errorf("wrote %d, reads back %d", learned, got)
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
	st.Want = learned
	s.setWantLocked(serial, learned)
	if werr != nil {
		st.Error = "restore: " + werr.Error()
	} else {
		st.Error = ""
		st.Value = learned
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
	if v != 0 {
		what = fmt.Sprintf("narrowed to %d", v)
	}
	when := ""
	if !clearedAt.IsZero() {
		when = " at " + clearedAt.In(loc).Format("15:04:05")
	}
	data := map[string]string{
		"value": strconv.Itoa(learned), "found": strconv.Itoa(v),
		"cleared_by": by, "woke": strconv.FormatBool(woke),
	}
	if !clearedAt.IsZero() {
		data["cleared_at"] = clearedAt.UTC().Format(time.RFC3339)
	}
	if werr != nil {
		data["error"] = werr.Error()
		slog.Error("stay-awake: could not restore", "device", name, "serial", serial, "found", v, "want", learned, "cleared_by", by, "error", werr)
		h.publishNotification(notify.Event{Event: "power.stay_awake_failed", DeviceID: serial, Data: data})
		if banner != nil && bannerDue {
			_ = banner.Notify("spyder-stay-awake-"+serial, "spyder could not keep "+name+" awake",
				fmt.Sprintf("Stay-awake was %s%s by %s, and restoring %d failed: %v", what, when, by, learned, werr))
		}
		return
	}
	slog.Warn("stay-awake: restored", "device", name, "serial", serial, "found", v, "value", learned,
		"cleared_at", clearedAt, "cleared_by", by, "woke", woke)
	h.publishNotification(notify.Event{Event: "power.stay_awake_restored", DeviceID: serial, Data: data})
	if banner != nil && bannerDue {
		msg := fmt.Sprintf("Stay-awake %s%s by %s. Restored to %d.", what, when, by, learned)
		if woke {
			msg += " Screen woken before it locked."
		}
		_ = banner.Notify("spyder-stay-awake-"+serial, "spyder kept "+name+" awake", msg)
	}
}

// blameStayAwake names who most likely cleared the setting at t: the
// reservation holder at that moment, else one that released just before.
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
	var holder, recent string
	var recentTo time.Time
	for dev, spans := range leases {
		if h.deviceIDForRef(dev) != serial {
			continue
		}
		for _, sp := range spans {
			end := sp.to
			if end.IsZero() {
				end = now
			}
			if !t.Before(sp.from.Add(-stayAwakeBlameSlack)) && !t.After(end.Add(stayAwakeBlameSlack)) {
				holder = sp.owner
			}
			if !sp.to.IsZero() && !t.Before(sp.to) && t.Sub(sp.to) <= stayAwakeBlameAfter && sp.to.After(recentTo) {
				recent, recentTo = sp.owner, sp.to
			}
		}
	}
	switch {
	case holder != "":
		return "reservation holder " + holder + via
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

// installLeaseHooks attaches the reservation observers the queue and
// stay-awake need, once.
func (h *Handler) installLeaseHooks() {
	h.leaseHookOnce.Do(func() {
		if h.reservations == nil {
			return
		}
		h.reservations.AddOnChange(func(kind string, r reservations.Reservation) {
			h.noteLeaseForStayAwake(kind, r)
			if kind == "released" || kind == "expired" {
				h.resvQueue().NoteHold(r.Device, time.Since(r.CreatedAt))
				// A holder's teardown may have cleared stay-awake; check
				// now, before the next holder starts. Both run outside
				// the store lock.
				h.kickStayAwake(r.Device)
				go h.serveQueue()
			}
		})
	})
}
