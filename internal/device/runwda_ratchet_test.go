// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"testing"
	"time"
)

// ratchetNow is the clock every decideRunwda cell shares.
var ratchetNow = time.Date(2026, 12, 6, 15, 4, 5, 0, time.UTC)

// runwdaCell is one input and the plan decideRunwda returns today.
// coversReturn marks the nine return sites. Boundary cells hit a return
// that another row already covers, one step to either side of a constant.
type runwdaCell struct {
	name         string
	view         *runwdaView
	want         runwdaPlan
	coversReturn bool
}

func TestRatchet_DecideRunwda(t *testing.T) {
	second := time.Second // the literal decideRunwda adds; not the named const
	dueLater := ratchetNow.Add(5 * time.Second)
	cells := []runwdaCell{
		{
			name:         "no_identity",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: false, DeviceUp: true, Attempts: 7, Edge: runwdaEdgeReappear},
			want:         runwdaPlan{Phase: "absent", Stop: true},
		},
		{
			name:         "device_down",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: false, Attempts: 7, Edge: runwdaEdgeReappear},
			want:         runwdaPlan{Phase: "absent", Stop: true},
		},
		{
			name:         "runner_ready",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, RunnerReady: true, Attempts: 4, Edge: runwdaEdgeReappear},
			want:         runwdaPlan{Phase: "ready", Stop: true},
		},
		{
			name:         "reserved",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, ReservedByOther: true, Attempts: 4, Edge: runwdaEdgeReappear},
			want:         runwdaPlan{Phase: "failed", Error: "device reserved by another owner", Stop: true},
		},
		{
			// Attempts 3 is the cap (runwdaMaxAttempts). Attempts 2 is the start row.
			name:         "attempts_at_cap",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, Attempts: 3, Edge: runwdaEdgeReappear},
			want:         runwdaPlan{Phase: "failed", Error: "runner did not become ready", Attempts: 3, Stop: true},
		},
		{
			name:         "initializer_busy_due_zero",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, InitializerBusy: true, Attempts: 1, Edge: runwdaEdgeReappear},
			want:         runwdaPlan{Phase: "starting", NextDue: ratchetNow.Add(second), Attempts: 1},
		},
		{
			// due.After(now): keep the existing due. due == now resets. Same return.
			name: "initializer_busy_due_in_future",
			view: &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, InitializerBusy: true, Attempts: 1, NextDue: dueLater, Edge: runwdaEdgeReappear},
			want: runwdaPlan{Phase: "starting", NextDue: dueLater, Attempts: 1},
		},
		{
			name: "initializer_busy_due_now",
			view: &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, InitializerBusy: true, Attempts: 1, NextDue: ratchetNow, Edge: runwdaEdgeReappear},
			want: runwdaPlan{Phase: "starting", NextDue: ratchetNow.Add(second), Attempts: 1},
		},
		{
			// now.Before(due). The elapsed cell (due == now) falls through to start.
			name:         "waiting_for_due",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, Attempts: 1, NextDue: ratchetNow.Add(time.Nanosecond), Edge: runwdaEdgeReappear},
			want:         runwdaPlan{Phase: "starting", NextDue: ratchetNow.Add(time.Nanosecond), Attempts: 1},
		},
		{
			name:         "edge_none",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, Attempts: 1, Edge: runwdaEdgeNone},
			want:         runwdaPlan{Phase: "absent", Stop: true},
		},
		{
			// One below the attempt cap, and the due-elapsed side of waiting_for_due.
			name:         "start_below_cap",
			coversReturn: true,
			view:         &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, Attempts: 2, Edge: runwdaEdgeReappear},
			want:         runwdaPlan{Start: true, Phase: "starting", NextDue: ratchetNow.Add(second), Attempts: 3},
		},
		{
			name: "due_elapsed_starts",
			view: &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, Attempts: 0, NextDue: ratchetNow, Edge: runwdaEdgeReappear},
			want: runwdaPlan{Start: true, Phase: "starting", NextDue: ratchetNow.Add(second), Attempts: 1},
		},
		{
			// Tick is the same return as reappear. A nil-or-other edge is edge_none.
			name: "edge_tick_starts",
			view: &runwdaView{Now: ratchetNow, HasIdentity: true, DeviceUp: true, Attempts: 0, Edge: runwdaEdgeTick},
			want: runwdaPlan{Start: true, Phase: "starting", NextDue: ratchetNow.Add(second), Attempts: 1},
		},
	}

	returns := 0
	for _, c := range cells {
		if c.coversReturn {
			returns++
		}
		t.Run(c.name, func(t *testing.T) {
			assertRunwdaPlan(t, c.view, c.want)
			if c.name == "no_identity" {
				assertRunwdaPlan(t, nil, c.want)
			}
		})
	}
	if returns != 9 {
		t.Fatalf("covered %d decideRunwda returns; want 9", returns)
	}
	if n := decideRunwdaReturnCount(t); n != returns {
		t.Fatalf("decideRunwda has %d returns; the table covers %d", n, returns)
	}
}

func assertRunwdaPlan(t *testing.T, v *runwdaView, want runwdaPlan) {
	t.Helper()
	got := decideRunwda(v)
	if got.Start != want.Start || got.Stop != want.Stop || got.Phase != want.Phase ||
		got.Error != want.Error || got.Attempts != want.Attempts || !got.NextDue.Equal(want.NextDue) {
		t.Fatalf("plan %+v; want %+v", got, &want)
	}
}

func TestRatchet_RunwdaSourceCounts(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "runwda.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	phases := map[string]bool{}
	var assigns []string
	var curFunc string
	ast.Inspect(file, func(n ast.Node) bool {
		if fn, ok := n.(*ast.FuncDecl); ok {
			curFunc = fn.Name.Name
		}
		if vs, ok := n.(*ast.ValueSpec); ok {
			for i, name := range vs.Names {
				if len(name.Name) < len("Automation") || name.Name[:len("Automation")] != "Automation" {
					continue
				}
				if i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if ok && lit.Kind == token.STRING {
					phases[lit.Value] = true
				}
			}
		}
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range as.Lhs {
			sel, ok := lhs.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "phase" || i >= len(as.Rhs) {
				continue
			}
			assigns = append(assigns, curFunc+" "+exprString(as.Rhs[i]))
		}
		return true
	})
	wantPhases := []string{`"absent"`, `"failed"`, `"ready"`, `"starting"`}
	if got := setKeys(phases); !sameStrings(got, wantPhases) {
		t.Fatalf("runwda phases %v; want %v", got, wantPhases)
	}
	sort.Strings(assigns)
	wantAssigns := []string{
		"attached AutomationAbsent",
		"attached AutomationReady",
		"disappeared AutomationAbsent",
		"plan plan.Phase",
		"publish phase",
		"reappear AutomationAbsent",
		"reappear AutomationReady",
		"reappear AutomationStarting",
		"report AutomationFailed",
		"report AutomationReady",
	}
	if !sameStrings(assigns, wantAssigns) {
		t.Fatalf("phase assignments %v; want %v", assigns, wantAssigns)
	}
}

func decideRunwdaReturnCount(t *testing.T) int {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "runwda.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "decideRunwda" || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			if _, ok := node.(*ast.ReturnStmt); ok {
				n++
			}
			return true
		})
	}
	return n
}

func exprString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return exprString(v.X) + "." + v.Sel.Name
	default:
		return ""
	}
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
