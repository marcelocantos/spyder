// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package health

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"testing"
)

// healthWant is the state, attempt count, and transition today's model
// produces. State strings are literals so a renamed constant fails the row.
type healthWant struct {
	state    string
	attempts int
	fired    bool
	from, to string
}

// healthStates is the order of every slice in healthTable.
var healthStates = []State{
	Healthy, Degraded, Recovering, NeedsAttention, AbsentExpected, AbsentUnexpected,
}

// healthTable is one cell per (state, event). RecoveryFailed uses
// MaxAttempts 2 and attempts 0, so the call lands one below the cap
// (attempts becomes 1). The at-cap cell and the MaxAttempts == 0 cell
// are separate rows.
var healthTable = map[string][]healthWant{
	"observe_true": {
		{"healthy", 0, false, "", ""},
		{"healthy", 0, true, "degraded", "healthy"},
		{"healthy", 0, true, "recovering", "healthy"},
		{"healthy", 0, true, "needs_attention", "healthy"},
		{"healthy", 0, true, "absent_expected", "healthy"},
		{"healthy", 0, true, "absent_unexpected", "healthy"},
	},
	"observe_false": {
		{"degraded", 0, true, "healthy", "degraded"},
		{"degraded", 0, false, "", ""},
		{"recovering", 0, false, "", ""},
		{"needs_attention", 0, false, "", ""},
		{"degraded", 0, true, "absent_expected", "degraded"},
		{"degraded", 0, true, "absent_unexpected", "degraded"},
	},
	"recovery_started": {
		{"healthy", 0, false, "", ""},
		{"recovering", 0, true, "degraded", "recovering"},
		{"recovering", 0, false, "", ""},
		{"recovering", 0, true, "needs_attention", "recovering"},
		{"recovering", 0, true, "absent_expected", "recovering"},
		{"recovering", 0, true, "absent_unexpected", "recovering"},
	},
	"recovery_failed": {
		{"degraded", 1, true, "healthy", "degraded"},
		{"degraded", 1, true, "degraded", "degraded"},
		{"degraded", 1, true, "recovering", "degraded"},
		{"degraded", 1, true, "needs_attention", "degraded"},
		{"degraded", 1, true, "absent_expected", "degraded"},
		{"degraded", 1, true, "absent_unexpected", "degraded"},
	},
	"recovery_succeeded": {
		{"healthy", 0, true, "healthy", "healthy"},
		{"healthy", 0, true, "degraded", "healthy"},
		{"healthy", 0, true, "recovering", "healthy"},
		{"healthy", 0, true, "needs_attention", "healthy"},
		{"healthy", 0, true, "absent_expected", "healthy"},
		{"healthy", 0, true, "absent_unexpected", "healthy"},
	},
	"mark_absent_expected": {
		{"absent_expected", 0, true, "healthy", "absent_expected"},
		{"absent_expected", 0, true, "degraded", "absent_expected"},
		{"absent_expected", 0, true, "recovering", "absent_expected"},
		{"absent_expected", 0, true, "needs_attention", "absent_expected"},
		{"absent_expected", 0, true, "absent_expected", "absent_expected"},
		{"absent_expected", 0, true, "absent_unexpected", "absent_expected"},
	},
	"mark_absent_unexpected": {
		{"absent_unexpected", 0, true, "healthy", "absent_unexpected"},
		{"absent_unexpected", 0, true, "degraded", "absent_unexpected"},
		{"absent_unexpected", 0, true, "recovering", "absent_unexpected"},
		{"absent_unexpected", 0, true, "needs_attention", "absent_unexpected"},
		{"absent_unexpected", 0, true, "absent_expected", "absent_unexpected"},
		{"absent_unexpected", 0, true, "absent_unexpected", "absent_unexpected"},
	},
	"mark_needs_attention": {
		{"needs_attention", 0, true, "healthy", "needs_attention"},
		{"needs_attention", 0, true, "degraded", "needs_attention"},
		{"needs_attention", 0, true, "recovering", "needs_attention"},
		{"needs_attention", 0, false, "", ""},
		{"needs_attention", 0, true, "absent_expected", "needs_attention"},
		{"needs_attention", 0, true, "absent_unexpected", "needs_attention"},
	},
}

func TestRatchet_HealthTransitions(t *testing.T) {
	if len(healthStates) != 6 || len(healthTable) != 8 {
		t.Fatalf("table shape: %d states, %d events; want 6 and 8", len(healthStates), len(healthTable))
	}
	for event, row := range healthTable {
		if len(row) != len(healthStates) {
			t.Fatalf("%s: %d cells; want %d", event, len(row), len(healthStates))
		}
		for i, state := range healthStates {
			want := row[i]
			name := string(state) + "/" + event
			t.Run(name, func(t *testing.T) {
				// MaxAttempts 2, attempts 0: RecoveryFailed ends at 1, one below the cap.
				assertHealth(t, state, event, 2, 0, want)
			})
		}
	}

	// One below the cap (the degraded/recovery_failed cell above) and one on it.
	t.Run("degraded/recovery_failed/at_cap", func(t *testing.T) {
		assertHealth(t, Degraded, "recovery_failed", 2, 1, healthWant{
			state: "needs_attention", attempts: 2, fired: true, from: "degraded", to: "needs_attention",
		})
	})
	// MaxAttempts == 0 never gives up: the entity stays Recovering.
	t.Run("recovering/recovery_failed/max_attempts_0", func(t *testing.T) {
		assertHealth(t, Recovering, "recovery_failed", 0, 0, healthWant{
			state: "recovering", attempts: 1, fired: true, from: "recovering", to: "recovering",
		})
	})
}

func assertHealth(t *testing.T, state State, event string, maxAttempts, attempts int, want healthWant) {
	t.Helper()
	snap, trans := applyHealth(state, event, maxAttempts, attempts)
	if string(snap.State) != want.state || snap.Attempts != want.attempts {
		t.Fatalf("state=%s attempts=%d; want state=%s attempts=%d", snap.State, snap.Attempts, want.state, want.attempts)
	}
	if want.fired {
		if len(trans) != 1 || string(trans[0].From) != want.from || string(trans[0].To) != want.to {
			got := "none"
			if len(trans) > 0 {
				got = string(trans[0].From) + "->" + string(trans[0].To)
			}
			t.Fatalf("transition %s (%d events); want %s->%s", got, len(trans), want.from, want.to)
		}
		return
	}
	if len(trans) != 0 {
		t.Fatalf("fired %s->%s; want no transition", trans[0].From, trans[0].To)
	}
}

func applyHealth(state State, event string, maxAttempts, attempts int) (EntitySnapshot, []Transition) {
	m := New()
	id := ID{Kind: KindDaemon, Name: "ratchet"}
	m.Register(id, KindDaemon, Policy{MaxAttempts: maxAttempts, BaseBackoff: 1})
	m.mu.Lock()
	e := m.entities[id]
	e.state = state
	e.attempts = attempts
	m.mu.Unlock()
	var got []Transition
	m.OnTransition(func(tr Transition) { got = append(got, tr) })
	switch event {
	case "observe_true":
		m.Observe(id, true, "detail")
	case "observe_false":
		m.Observe(id, false, "detail")
	case "recovery_started":
		m.RecoveryStarted(id)
	case "recovery_failed":
		m.RecoveryFailed(id, "detail")
	case "recovery_succeeded":
		m.RecoverySucceeded(id)
	case "mark_absent_expected":
		m.MarkAbsent(id, true, "detail")
	case "mark_absent_unexpected":
		m.MarkAbsent(id, false, "detail")
	case "mark_needs_attention":
		m.MarkNeedsAttention(id, "detail")
	default:
		panic("unknown health event " + event)
	}
	snap, ok := m.Get(id)
	if !ok {
		panic("health entity missing after " + event)
	}
	return snap, got
}

// TestRatchet_HealthSourceCounts fails when a state constant or an exported
// state writer appears without a row in the table above.
func TestRatchet_HealthSourceCounts(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "model.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]bool{}
	var writers []string
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.CONST {
				continue
			}
			for _, spec := range d.Specs {
				vs := spec.(*ast.ValueSpec)
				id, ok := vs.Type.(*ast.Ident)
				if !ok || id.Name != "State" || len(vs.Values) != 1 {
					continue
				}
				lit, ok := vs.Values[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				states[lit.Value] = true
			}
		case *ast.FuncDecl:
			if d.Body == nil || !d.Name.IsExported() || !recvIsModel(d) || !writesState(d) {
				continue
			}
			writers = append(writers, d.Name.Name)
		}
	}
	wantStates := []string{
		`"absent_expected"`, `"absent_unexpected"`, `"degraded"`, `"healthy"`,
		`"needs_attention"`, `"recovering"`,
	}
	if got := setKeys(states); !sameStrings(got, wantStates) {
		t.Fatalf("health states %v; want %v", got, wantStates)
	}
	wantWriters := []string{
		"MarkAbsent", "MarkNeedsAttention", "Observe", "RecoveryFailed",
		"RecoveryStarted", "RecoverySucceeded", "Register",
	}
	sort.Strings(writers)
	if !sameStrings(writers, wantWriters) {
		t.Fatalf("health mutators %v; want %v", writers, wantWriters)
	}
}

func recvIsModel(fn *ast.FuncDecl) bool {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return false
	}
	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	id, ok := star.X.(*ast.Ident)
	return ok && id.Name == "Model"
}

func writesState(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range v.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if ok && sel.Sel.Name == "state" {
					found = true
				}
			}
		case *ast.CompositeLit:
			for _, elt := range v.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				id, ok := kv.Key.(*ast.Ident)
				if ok && id.Name == "state" {
					found = true
				}
			}
		}
		return true
	})
	return found
}

func setKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
