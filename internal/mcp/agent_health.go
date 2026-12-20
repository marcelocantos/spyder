// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/notice"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/paths"
)

// agentNote is the last human notice posted for one device.
// phase is "approval" (a person was asked), "cleared" (that ask was
// withdrawn because the machine took over, and a ready notice is still
// owed), or "ready".
type agentNote struct {
	phase string
	body  string
}

func newAgentNoticeSink() notice.Sink {
	banner := health.NewMacOSNotifier()
	return &notice.Jevons{Fallback: notice.Banner{Notify: banner.Notify, ClearFn: banner.Clear}}
}

// NewNoticeSink is where the daemon's operator notices go: the jevons
// notify CLI, or a macOS banner without it.
func NewNoticeSink() notice.Sink { return newAgentNoticeSink() }

// bindAgentHealth attaches persistence and notices, then restores the
// previous process's record so a restart does not launch a new prompt.
func (h *Handler) bindAgentHealth(sup *agent.Supervisor, host *device.AutomationHost) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.agents = sup
	h.agentHost = host
	if h.agentSink == nil {
		h.agentSink = newAgentNoticeSink()
	}
	if h.agentHealthPath == "" {
		h.agentHealthPath = filepath.Join(paths.Base(), "agent-health.json")
	}
	h.mu.Unlock()
	h.restoreAgentHealth()
}

func (h *Handler) tryAgent(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.agentStop || id == "" {
		return false
	}
	if h.agentBusy == nil {
		h.agentBusy = map[string]bool{}
	}
	if h.agentBusy[id] {
		return false
	}
	h.agentBusy[id] = true
	return true
}

func (h *Handler) doneAgent(id string) {
	h.mu.Lock()
	delete(h.agentBusy, id)
	h.mu.Unlock()
}

// noticeDeliveryBudget is how long one notice may occupy the delivery
// lock. It outlasts the jevons subprocess budget so a killed notify
// can still fall back to a banner before the next notice starts.
var noticeDeliveryBudget = 6 * time.Second

// noteAgent records one snapshot, persists it, then delivers the
// operator notice. Persistence happens first, and delivery does not
// run on the supervision pass: a hung jevons or banner cannot strand it.
// The same human action is not posted twice.
func (h *Handler) noteAgent(snap agent.Snapshot) {
	if h == nil || snap.DeviceID == "" {
		return
	}
	h.recordAgentHealth(snap)
	raise := h.planAgentNotice(snap)
	h.saveAgentHealth()
	if raise != nil {
		h.deliverAgentNotice(snap.DeviceID, raise)
	}
}

// noticeSlot is the newest delivery planned for one device. seq moves
// only forward. A call whose seq is no longer newest is dropped, and a
// call that already entered the sink re-asserts latest when it finishes.
type noticeSlot struct {
	mu     sync.Mutex
	seq    uint64
	latest func()
}

func (h *Handler) noticeSlot(id string) *noticeSlot {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.noticeSlots == nil {
		h.noticeSlots = map[string]*noticeSlot{}
	}
	slot := h.noticeSlots[id]
	if slot == nil {
		slot = &noticeSlot{}
		h.noticeSlots[id] = slot
	}
	return slot
}

func (h *Handler) deliverAgentNotice(deviceID string, fn func()) {
	if h == nil || deviceID == "" || fn == nil {
		return
	}
	slot := h.noticeSlot(deviceID)
	slot.mu.Lock()
	slot.seq++
	seq := slot.seq
	slot.latest = fn
	slot.mu.Unlock()

	h.noticeWG.Add(1)
	go h.runNotice(deviceID, seq, fn)
}

// runNotice delivers fn unless a newer state for the device was planned
// before the sink call. The delivery lock is not FIFO, and it is released
// when the budget runs out while the sink call is still going. When that
// call returns, the newest state is delivered again so a late raise cannot
// be the last write.
func (h *Handler) runNotice(deviceID string, seq uint64, fn func()) {
	defer h.noticeWG.Done()
	h.noticeMu.Lock()
	defer h.noticeMu.Unlock()
	for {
		slot := h.noticeSlot(deviceID)
		slot.mu.Lock()
		latestSeq, latestFn := slot.seq, slot.latest
		slot.mu.Unlock()
		if latestSeq != seq || fn == nil {
			return
		}
		done := make(chan struct{})
		go func(call func()) {
			call()
			close(done)
		}(fn)
		timer := time.NewTimer(noticeDeliveryBudget)
		select {
		case <-done:
			timer.Stop()
		case <-timer.C:
			slog.Warn("agent notice delivery timed out", "device", deviceID)
			h.noticeMu.Unlock()
			<-done
			h.noticeMu.Lock()
		}
		slot.mu.Lock()
		latestSeq, latestFn = slot.seq, slot.latest
		slot.mu.Unlock()
		if latestSeq == seq || latestFn == nil {
			return
		}
		seq = latestSeq
		fn = latestFn
	}
}

// syncAgentNotices waits until queued notice deliveries finish. Tests
// use it. A sink call that never returns is waited on. A call that
// outruns noticeDeliveryBudget still finishes, then re-asserts the
// newest state for that device.
func (h *Handler) syncAgentNotices() {
	if h != nil {
		h.noticeWG.Wait()
	}
}

func (h *Handler) agentLabel(id string) string {
	if h != nil && h.inventory != nil {
		if entry, ok := h.inventory.Lookup(id); ok && entry.Alias != "" {
			return entry.Alias
		}
	}
	if id == "" {
		return "the device"
	}
	return id
}

func (h *Handler) recordAgentHealth(snap agent.Snapshot) {
	if h.health == nil {
		return
	}
	label := h.agentLabel(snap.DeviceID)
	id := health.ID{Kind: health.KindDevice, Name: label, Layer: "automation"}
	detail := agentHealthDetail(snap, label)
	model := h.health.Model()
	switch {
	case snap.Ready:
		model.Observe(id, true, detail)
	case agent.HumanBlocker(snap.Health.Blocker):
		model.MarkNeedsAttention(id, detail)
	default:
		model.Observe(id, false, detail)
	}
}

func agentHealthDetail(snap agent.Snapshot, label string) string {
	var b strings.Builder
	if snap.Ready && snap.Health.Blocker == "" {
		b.WriteString("ready")
	} else if snap.Health.Blocker != "" {
		fmt.Fprintf(&b, "blocker=%s", snap.Health.Blocker)
	} else {
		fmt.Fprintf(&b, "condition=%s", snap.Condition)
	}
	if !snap.Health.BlockedSince.IsZero() {
		fmt.Fprintf(&b, " since=%s", snap.Health.BlockedSince.Format(time.RFC3339))
	}
	recovery := snap.Health.Recovery
	if agent.HumanBlocker(snap.Health.Blocker) {
		if action := agent.Action(snap.Health.Blocker, label); action != "" {
			recovery = action
		}
	} else if recovery == "" {
		recovery = agent.Action(snap.Health.Blocker, label)
	}
	if recovery != "" {
		fmt.Fprintf(&b, " recovery=%s", recovery)
	}
	if !snap.Health.LastVerified.IsZero() {
		fmt.Fprintf(&b, " last_verified=%s", snap.Health.LastVerified.Format(time.RFC3339))
		if snap.Health.LastVerifiedDetail != "" {
			fmt.Fprintf(&b, " (%s)", snap.Health.LastVerifiedDetail)
		}
	}
	return b.String()
}

// presentAgent names the device by its alias in the one recovery
// sentence. The supervisor stores the id; the owner reads the name.
func (h *Handler) presentAgent(snap agent.Snapshot) agent.Snapshot {
	blocker := snap.Health.Blocker
	if !agent.HumanBlocker(blocker) {
		return snap
	}
	action := agent.Action(blocker, h.agentLabel(snap.DeviceID))
	if action == "" {
		return snap
	}
	snap.Health.Recovery = action
	if snap.Consent == nil && !snap.ConsentPending {
		snap.Recovery = action
	}
	return snap
}

func approvalKey(id string) string { return "device:" + id + "/approval" }
func readyKey(id string) string    { return "device:" + id + "/ready" }

// planAgentNotice decides the one notice transition for this snapshot
// and remembers it. The returned function performs the delivery outside
// the handler lock.
func (h *Handler) planAgentNotice(snap agent.Snapshot) func() {
	label := h.agentLabel(snap.DeviceID)
	blocker := snap.Health.Blocker
	body := agent.Action(blocker, label)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.agentNoted == nil {
		h.agentNoted = map[string]agentNote{}
	}
	prev := h.agentNoted[snap.DeviceID]
	id := snap.DeviceID
	if agent.HumanBlocker(blocker) && body != "" {
		if prev.phase == "approval" && prev.body == body {
			return nil
		}
		h.agentNoted[id] = agentNote{phase: "approval", body: body}
		return func() { h.deliverApproval(id, label, blocker, body) }
	}
	if snap.Ready && (prev.phase == "approval" || prev.phase == "cleared") {
		readyTitle := label + " automation is ready"
		h.agentNoted[id] = agentNote{phase: "ready", body: readyTitle}
		return func() { h.deliverReady(id, readyTitle) }
	}
	if prev.phase == "approval" {
		h.agentNoted[id] = agentNote{phase: "cleared"}
		return func() { h.withdrawApproval(id) }
	}
	return nil
}

func (h *Handler) deliverApproval(id, label, blocker, body string) {
	sink := h.noticeSink()
	if sink != nil {
		if err := sink.Clear(readyKey(id)); err != nil {
			slog.Warn("agent notice clear ready", "device", id, "error", err)
		}
		if err := sink.Raise(notice.Notice{
			Key:      approvalKey(id),
			Title:    "Approval needed on " + label,
			Body:     body,
			Severity: notice.SeverityWarning,
		}); err != nil {
			slog.Warn("agent notice raise", "device", id, "error", err)
		}
	}
	h.publishNotification(notify.Event{
		Event:    "agent.attention",
		DeviceID: id,
		Device:   label,
		Data:     map[string]string{"blocker": blocker, "action": body},
	})
}

func (h *Handler) deliverReady(id, title string) {
	sink := h.noticeSink()
	if sink != nil {
		if err := sink.Clear(approvalKey(id)); err != nil {
			slog.Warn("agent notice clear approval", "device", id, "error", err)
		}
		if err := sink.Raise(notice.Notice{Key: readyKey(id), Title: title, Severity: notice.SeverityInfo}); err != nil {
			slog.Warn("agent notice ready", "device", id, "error", err)
		}
	}
	h.publishNotification(notify.Event{Event: "agent.ready", DeviceID: id, Data: map[string]string{}})
}

func (h *Handler) withdrawApproval(id string) {
	sink := h.noticeSink()
	if sink == nil {
		return
	}
	if err := sink.Clear(approvalKey(id)); err != nil {
		slog.Warn("agent notice withdraw", "device", id, "error", err)
	}
}

func (h *Handler) noticeSink() notice.Sink {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.agentSink
}

// agentHealthPriorName sits beside agent-health.json. The running
// daemon writes it before an upgrade so the first start, which has no
// agent-health.json yet, still knows which devices are waiting on consent.
const agentHealthPriorName = "agent-health.prior.json"

type agentHealthFile struct {
	Devices map[string]agentHealthRec `json:"devices"`
}

type agentHealthRec struct {
	Condition          string    `json:"condition,omitempty"`
	Consent            string    `json:"consent,omitempty"`
	Attempts           int       `json:"attempts,omitempty"`
	Blocker            string    `json:"blocker,omitempty"`
	BlockedSince       time.Time `json:"blocked_since,omitempty"`
	LastVerified       time.Time `json:"last_verified,omitempty"`
	LastVerifiedDetail string    `json:"last_verified_detail,omitempty"`
	Recovery           string    `json:"recovery,omitempty"`
}

func (h *Handler) saveAgentHealth() {
	h.agentSaveMu.Lock()
	defer h.agentSaveMu.Unlock()
	h.mu.Lock()
	path := h.agentHealthPath
	sup := h.agents
	host := h.agentHost
	h.mu.Unlock()
	if path == "" || sup == nil {
		return
	}
	recs := map[string]agentHealthRec{}
	for _, snap := range sup.Snapshots() {
		rec := agentHealthRec{
			Condition:          string(snap.Condition),
			Attempts:           snap.Attempts,
			Blocker:            snap.Health.Blocker,
			BlockedSince:       snap.Health.BlockedSince,
			LastVerified:       snap.Health.LastVerified,
			LastVerifiedDetail: snap.Health.LastVerifiedDetail,
			Recovery:           snap.Health.Recovery,
		}
		if host != nil {
			rec.Consent = host.ConsentMessage(snap.DeviceID)
		}
		if rec.Consent == "" && (snap.Condition == agent.CondConsentRequired || snap.Health.Blocker == agent.BlockerConsentRequired) {
			rec.Consent = snap.Health.Recovery
			if rec.Consent == "" {
				rec.Consent = snap.Recovery
			}
		}
		if rec.Condition == "" && rec.Consent == "" && rec.Attempts == 0 && rec.Blocker == "" && rec.LastVerified.IsZero() {
			continue
		}
		recs[snap.DeviceID] = rec
	}
	body, err := json.MarshalIndent(agentHealthFile{Devices: recs}, "", "  ")
	if err != nil {
		slog.Warn("agent health encode", "error", err)
		return
	}
	body = append(body, '\n')
	if previous, err := os.ReadFile(path); err == nil && string(previous) == string(body) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		slog.Warn("agent health mkdir", "error", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		slog.Warn("agent health write", "error", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		slog.Warn("agent health rename", "error", err)
	}
}

func (h *Handler) restoreAgentHealth() {
	h.mu.Lock()
	path := h.agentHealthPath
	sup := h.agents
	host := h.agentHost
	h.mu.Unlock()
	if path == "" || sup == nil {
		return
	}
	prior := filepath.Join(filepath.Dir(path), agentHealthPriorName)
	fromPrior := false
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("agent health read", "error", err)
			return
		}
		// The first start after an upgrade has no agent-health.json.
		// The previous daemon's blockers were exported beside it.
		// The export is consumed once, after it has been written back
		// to the primary file, so a later start cannot resurrect it.
		raw, err = os.ReadFile(prior)
		if err != nil {
			if !os.IsNotExist(err) {
				slog.Warn("agent health prior read", "error", err)
			}
			return
		}
		fromPrior = true
	}
	var file agentHealthFile
	if err := json.Unmarshal(raw, &file); err != nil {
		slog.Warn("agent health decode", "error", err)
		return
	}
	for id, rec := range file.Devices {
		if host != nil && rec.Consent != "" {
			host.RestoreConsent(id, rec.Consent)
		}
		sup.Restore(id, agent.RestorePoint{
			Condition:          agent.Condition(rec.Condition),
			Attempts:           rec.Attempts,
			Blocker:            rec.Blocker,
			BlockedSince:       rec.BlockedSince,
			LastVerified:       rec.LastVerified,
			LastVerifiedDetail: rec.LastVerifiedDetail,
			Recovery:           rec.Recovery,
		})
	}
	if !fromPrior {
		return
	}
	h.saveAgentHealth()
	if _, err := os.Stat(path); err != nil {
		slog.Warn("agent health prior kept; primary was not written", "error", err)
		return
	}
	if err := os.Rename(prior, prior+".consumed"); err != nil {
		slog.Warn("agent health prior consume", "error", err)
	}
}
