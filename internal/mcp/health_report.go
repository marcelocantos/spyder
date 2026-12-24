// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"sort"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/goios"
	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/wedge"
)

// HealthReport is the full GET /api/v1/health body (🎯T99.5 / T99.6):
// the live model snapshot plus doctor/wedge shared finding and in-flight
// tool calls so `spyder status` can show WHAT is stuck.
type HealthReport struct {
	IOSSetupPressure []goios.SetupPressure   `json:"ios_setup_pressure,omitempty"`
	At               time.Time               `json:"at"`
	Entities         []health.EntitySnapshot `json:"entities"`
	DoctorFinding    wedge.DoctorFinding     `json:"doctor_finding"`
	InFlight         []InFlightOp            `json:"in_flight"`
	// OwnerGate is "off" while SPYDER_OWNER_GATE=off lets any caller act
	// as this Mac's owner, else "on".
	OwnerGate string `json:"owner_gate"`
	// SudoGrants is what the daemon found at start about its passwordless
	// sudo grants (nil until it has looked).
	SudoGrants *wedge.SudoGrants `json:"sudo_grants,omitempty"`
	// ListenIssues are faults in how the daemon holds its listening
	// addresses, such as a failed bind of [::1] beside 127.0.0.1.
	ListenIssues []string `json:"listen_issues,omitempty"`
	// Redacted marks the view a caller without the owner's credential gets,
	// so a reader can tell "nothing in flight" from "not shown to you".
	IsRedacted bool `json:"redacted,omitempty"`
}

var (
	listenIssuesMu sync.Mutex
	listenIssues   = map[string]string{}
)

// SetListenIssue records a fault in how the daemon holds a listening
// address, under key; an empty msg clears it. Health, status and doctor
// show what is recorded.
func SetListenIssue(key, msg string) {
	listenIssuesMu.Lock()
	defer listenIssuesMu.Unlock()
	if msg == "" {
		delete(listenIssues, key)
		return
	}
	listenIssues[key] = msg
}

func currentListenIssues() []string {
	listenIssuesMu.Lock()
	defer listenIssuesMu.Unlock()
	out := make([]string, 0, len(listenIssues))
	for _, msg := range listenIssues {
		out = append(out, msg)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

// Redacted is the view a caller without the owner's credential gets: the
// model's entities, whether the gate is on, and the listen faults. What
// the daemon found about sudo grants (file paths), the doctor finding's
// detail and the calls in flight (verbs and devices) are the owner's.
func (r HealthReport) Redacted() HealthReport {
	return HealthReport{
		At:            r.At,
		Entities:      r.Entities,
		DoctorFinding: wedge.DoctorFinding{Wedged: r.DoctorFinding.Wedged, UpdatedAt: r.DoctorFinding.UpdatedAt},
		InFlight:      []InFlightOp{},
		OwnerGate:     r.OwnerGate,
		ListenIssues:  r.ListenIssues,
		IsRedacted:    true,
	}
}

// HealthReport builds the unified health surface for REST, status, and health().
func (h *Handler) HealthReport() HealthReport {
	var snap health.Snapshot
	if h != nil && h.health != nil {
		snap = h.health.Model().Snapshot()
	}
	ops := h.InFlightOps()
	if ops == nil {
		ops = []InFlightOp{}
	}
	ents := snap.Entities
	if ents == nil {
		ents = []health.EntitySnapshot{}
	}
	return HealthReport{
		IOSSetupPressure: goios.SetupPressures(),
		At:               snap.At,
		Entities:         ents,
		DoctorFinding:    wedge.LastDoctorFinding(),
		InFlight:         ops,
		OwnerGate:        ownerGateState(),
		SudoGrants:       wedge.LastSudoGrants(),
		ListenIssues:     currentListenIssues(),
	}
}

// Snapshot returns the model-only view (entities) for callers that do not
// need doctor/in-flight enrichment.
func (r HealthReport) Snapshot() health.Snapshot {
	return health.Snapshot{At: r.At, Entities: r.Entities}
}
