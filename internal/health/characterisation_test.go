// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package health

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"testing"
)

// Characterisation of health.Model as it behaves today (🎯T272).
// The rows are the oracle. A new state constant or a new *Model method
// that writes state fails these tests until a row is added and the
// baseline count below is moved on purpose. Nothing here changes the
// transitions.

type healthEvent string

const (
	evObserveTrue          healthEvent = "Observe true"
	evObserveFalse         healthEvent = "Observe false"
	evRecoveryStarted      healthEvent = "RecoveryStarted"
	evRecoveryFailed       healthEvent = "RecoveryFailed"
	evRecoverySucceeded    healthEvent = "RecoverySucceeded"
	evMarkAbsentExpected   healthEvent = "MarkAbsent expected"
	evMarkAbsentUnexpected healthEvent = "MarkAbsent unexpected"
	evMarkNeedsAttention   healthEvent = "MarkNeedsAttention"
)

// healthEventOrder is the eight events from the state-machines lens.
// RecoveryFailed in the 48-row table uses MaxAttempts > 0 and a fresh
// attempt counter, so it takes the degrade branch. MaxAttempts == 0 is
// the extra row in TestHealthRecoveryFailedMaxAttemptsZero.
var healthEventOrder = []healthEvent{
	evObserveTrue,
	evObserveFalse,
	evRecoveryStarted,
	evRecoveryFailed,
	evRecoverySucceeded,
	evMarkAbsentExpected,
	evMarkAbsentUnexpected,
	evMarkNeedsAttention,
}

// healthStateNames is the source order of the State constants.
var healthStateNames = []string{
	"Healthy",
	"Degraded",
	"Recovering",
	"NeedsAttention",
	"AbsentExpected",
	"AbsentUnexpected",
}

var healthStates = []State{
	Healthy,
	Degraded,
	Recovering,
	NeedsAttention,
	AbsentExpected,
	AbsentUnexpected,
}

// healthMutatorNames are the seven *Model methods that write an entity's
// state. ensureEntity only plants the initial Healthy record for an
// unknown id; it is not one of them.
var healthMutatorNames = []string{
	"Register",
	"Observe",
	"RecoveryStarted",
	"RecoveryFailed",
	"RecoverySucceeded",
	"MarkAbsent",
	"MarkNeedsAttention",
}

const (
	healthStateBaseline   = 6
	healthMutatorBaseline = 7
	healthEventBaseline   = 8
	healthPairBaseline    = healthStateBaseline * healthEventBaseline // 48
)

type healthRow struct {
	from     State
	event    healthEvent
	to       State
	fired    bool
	attempts int
}

// healthStateEventRows is one named row per state×event pair.
// fired is whether a Transition is emitted. attempts is the counter
// after the event, starting from zero.
func healthStateEventRows() []healthRow {
	return []healthRow{
		{Healthy, evObserveTrue, Healthy, false, 0},
		{Degraded, evObserveTrue, Healthy, true, 0},
		{Recovering, evObserveTrue, Healthy, true, 0},
		{NeedsAttention, evObserveTrue, Healthy, true, 0},
		{AbsentExpected, evObserveTrue, Healthy, true, 0},
		{AbsentUnexpected, evObserveTrue, Healthy, true, 0},

		{Healthy, evObserveFalse, Degraded, true, 0},
		{Degraded, evObserveFalse, Degraded, false, 0},
		{Recovering, evObserveFalse, Recovering, false, 0},
		{NeedsAttention, evObserveFalse, NeedsAttention, false, 0},
		{AbsentExpected, evObserveFalse, Degraded, true, 0},
		{AbsentUnexpected, evObserveFalse, Degraded, true, 0},

		{Healthy, evRecoveryStarted, Healthy, false, 0},
		{Degraded, evRecoveryStarted, Recovering, true, 0},
		{Recovering, evRecoveryStarted, Recovering, false, 0},
		{NeedsAttention, evRecoveryStarted, Recovering, true, 0},
		{AbsentExpected, evRecoveryStarted, Recovering, true, 0},
		{AbsentUnexpected, evRecoveryStarted, Recovering, true, 0},

		// MaxAttempts is 3 and attempts starts at 0, so one RecoveryFailed
		// returns to Degraded and still emits a transition, including a
		// self-transition.
		{Healthy, evRecoveryFailed, Degraded, true, 1},
		{Degraded, evRecoveryFailed, Degraded, true, 1},
		{Recovering, evRecoveryFailed, Degraded, true, 1},
		{NeedsAttention, evRecoveryFailed, Degraded, true, 1},
		{AbsentExpected, evRecoveryFailed, Degraded, true, 1},
		{AbsentUnexpected, evRecoveryFailed, Degraded, true, 1},

		{Healthy, evRecoverySucceeded, Healthy, true, 0},
		{Degraded, evRecoverySucceeded, Healthy, true, 0},
		{Recovering, evRecoverySucceeded, Healthy, true, 0},
		{NeedsAttention, evRecoverySucceeded, Healthy, true, 0},
		{AbsentExpected, evRecoverySucceeded, Healthy, true, 0},
		{AbsentUnexpected, evRecoverySucceeded, Healthy, true, 0},

		{Healthy, evMarkAbsentExpected, AbsentExpected, true, 0},
		{Degraded, evMarkAbsentExpected, AbsentExpected, true, 0},
		{Recovering, evMarkAbsentExpected, AbsentExpected, true, 0},
		{NeedsAttention, evMarkAbsentExpected, AbsentExpected, true, 0},
		{AbsentExpected, evMarkAbsentExpected, AbsentExpected, true, 0},
		{AbsentUnexpected, evMarkAbsentExpected, AbsentExpected, true, 0},

		{Healthy, evMarkAbsentUnexpected, AbsentUnexpected, true, 0},
		{Degraded, evMarkAbsentUnexpected, AbsentUnexpected, true, 0},
		{Recovering, evMarkAbsentUnexpected, AbsentUnexpected, true, 0},
		{NeedsAttention, evMarkAbsentUnexpected, AbsentUnexpected, true, 0},
		{AbsentExpected, evMarkAbsentUnexpected, AbsentUnexpected, true, 0},
		{AbsentUnexpected, evMarkAbsentUnexpected, AbsentUnexpected, true, 0},

		{Healthy, evMarkNeedsAttention, NeedsAttention, true, 0},
		{Degraded, evMarkNeedsAttention, NeedsAttention, true, 0},
		{Recovering, evMarkNeedsAttention, NeedsAttention, true, 0},
		{NeedsAttention, evMarkNeedsAttention, NeedsAttention, false, 0},
		{AbsentExpected, evMarkNeedsAttention, NeedsAttention, true, 0},
		{AbsentUnexpected, evMarkNeedsAttention, NeedsAttention, true, 0},
	}
}

func TestHealthStateEventTable(t *testing.T) {
	rows := healthStateEventRows()
	if len(rows) != healthPairBaseline {
		t.Fatalf("table has %d rows; baseline is %d", len(rows), healthPairBaseline)
	}
	seen := map[string]int{}
	for _, row := range rows {
		seen[string(row.from)+"\x00"+string(row.event)]++
	}
	if len(healthStates) != healthStateBaseline || len(healthEventOrder) != healthEventBaseline {
		t.Fatalf("state list %d, event list %d; baselines %d and %d", len(healthStates), len(healthEventOrder), healthStateBaseline, healthEventBaseline)
	}
	for _, st := range healthStates {
		for _, ev := range healthEventOrder {
			if n := seen[string(st)+"\x00"+string(ev)]; n != 1 {
				t.Fatalf("%s × %s appears %d times; want one row", st, ev, n)
			}
		}
	}

	for _, row := range rows {
		t.Run(string(row.from)+" "+string(row.event), func(t *testing.T) {
			m := New()
			id := ID{Kind: KindDaemon, Name: "entity"}
			reachHealth(t, m, id, row.from)
			var got []Transition
			m.OnTransition(func(tr Transition) { got = append(got, tr) })
			applyHealth(m, id, row.event)
			snap, ok := m.Get(id)
			if !ok {
				t.Fatal("entity missing after the event")
			}
			if snap.State != row.to || snap.Attempts != row.attempts {
				t.Fatalf("state=%s attempts=%d; want state=%s attempts=%d", snap.State, snap.Attempts, row.to, row.attempts)
			}
			if !row.fired {
				if len(got) != 0 {
					t.Fatalf("emitted %v; want no transition", got)
				}
				return
			}
			if len(got) != 1 || got[0].From != row.from || got[0].To != row.to {
				t.Fatalf("transitions %v; want one %s → %s", got, row.from, row.to)
			}
		})
	}
}

// TestHealthRecoveryFailedMaxAttemptsZero is the branch the 48-row table
// does not take: MaxAttempts == 0 never gives up, so the entity stays
// Recovering and the transition still fires.
func TestHealthRecoveryFailedMaxAttemptsZero(t *testing.T) {
	m := New()
	id := ID{Kind: KindDaemon, Name: "entity"}
	m.Register(id, KindDaemon, Policy{MaxAttempts: 0})
	m.Observe(id, false, "setup")
	m.RecoveryStarted(id)
	if got := stateOf(m, id); got != Recovering {
		t.Fatalf("setup landed in %s", got)
	}
	var got []Transition
	m.OnTransition(func(tr Transition) { got = append(got, tr) })
	m.RecoveryFailed(id, "still trying")
	snap, ok := m.Get(id)
	if !ok {
		t.Fatal("entity missing")
	}
	if snap.State != Recovering || snap.Attempts != 1 {
		t.Fatalf("state=%s attempts=%d; want Recovering attempts=1", snap.State, snap.Attempts)
	}
	if len(got) != 1 || got[0].From != Recovering || got[0].To != Recovering {
		t.Fatalf("transitions %v; want one Recovering → Recovering", got)
	}
}

func TestHealthLifecycleCounts(t *testing.T) {
	if len(healthStateNames) != healthStateBaseline {
		t.Fatalf("state table has %d names; baseline is %d", len(healthStateNames), healthStateBaseline)
	}
	if got := scanHealthStates(t); !reflect.DeepEqual(got, healthStateNames) {
		t.Fatalf("model.go State constants are %v; the table names %v", got, healthStateNames)
	}
	if len(healthMutatorNames) != healthMutatorBaseline {
		t.Fatalf("mutator table has %d names; baseline is %d", len(healthMutatorNames), healthMutatorBaseline)
	}
	if got := scanHealthMutators(t); !reflect.DeepEqual(got, healthMutatorNames) {
		t.Fatalf("state-writing *Model methods are %v; the table names %v", got, healthMutatorNames)
	}
	if len(healthStateEventRows()) != healthPairBaseline {
		t.Fatalf("pair table drifted from %d", healthPairBaseline)
	}
}

func reachHealth(t *testing.T, m *Model, id ID, state State) {
	t.Helper()
	m.Register(id, KindDaemon, Policy{MaxAttempts: 3})
	switch state {
	case Healthy:
	case Degraded:
		m.Observe(id, false, "setup")
	case Recovering:
		m.Observe(id, false, "setup")
		m.RecoveryStarted(id)
	case NeedsAttention:
		m.MarkNeedsAttention(id, "setup")
	case AbsentExpected:
		m.MarkAbsent(id, true, "setup")
	case AbsentUnexpected:
		m.MarkAbsent(id, false, "setup")
	default:
		t.Fatalf("no setup for %s", state)
	}
	if got := stateOf(m, id); got != state {
		t.Fatalf("setup %s landed in %s", state, got)
	}
}

func applyHealth(m *Model, id ID, ev healthEvent) {
	switch ev {
	case evObserveTrue:
		m.Observe(id, true, "probe")
	case evObserveFalse:
		m.Observe(id, false, "probe")
	case evRecoveryStarted:
		m.RecoveryStarted(id)
	case evRecoveryFailed:
		m.RecoveryFailed(id, "attempt failed")
	case evRecoverySucceeded:
		m.RecoverySucceeded(id)
	case evMarkAbsentExpected:
		m.MarkAbsent(id, true, "gone")
	case evMarkAbsentUnexpected:
		m.MarkAbsent(id, false, "gone")
	case evMarkNeedsAttention:
		m.MarkNeedsAttention(id, "human")
	default:
		panic("unknown health event " + string(ev))
	}
}

func parseGoFile(t *testing.T, name string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func scanHealthStates(t *testing.T) []string {
	t.Helper()
	f := parseGoFile(t, "model.go")
	var names []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			id, ok := vs.Type.(*ast.Ident)
			if !ok || id.Name != "State" {
				continue
			}
			for _, n := range vs.Names {
				names = append(names, n.Name)
			}
		}
	}
	return names
}

func scanHealthMutators(t *testing.T) []string {
	t.Helper()
	f := parseGoFile(t, "model.go")
	var names []string
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || !isPtrRecv(fd, "Model") || !writesEntityState(fd) {
			continue
		}
		names = append(names, fd.Name.Name)
	}
	return names
}

func isPtrRecv(fd *ast.FuncDecl, typeName string) bool {
	if fd == nil || fd.Recv == nil || len(fd.Recv.List) != 1 {
		return false
	}
	star, ok := fd.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	id, ok := star.X.(*ast.Ident)
	return ok && id.Name == typeName
}

// writesEntityState reports whether fn stores an entity state. An
// unexported method counts only when it assigns .state, so ensureEntity's
// initial composite literal stays out of the mutator list. An exported
// method also counts when it builds the entity with a state: field.
func writesEntityState(fd *ast.FuncDecl) bool {
	if fd.Body == nil {
		return false
	}
	exported := fd.Name.IsExported()
	found := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if ok && sel.Sel.Name == "state" {
					found = true
				}
			}
		case *ast.KeyValueExpr:
			key, ok := x.Key.(*ast.Ident)
			if ok && key.Name == "state" && exported {
				found = true
			}
		}
		return true
	})
	return found
}
