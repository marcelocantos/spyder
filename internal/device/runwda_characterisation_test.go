// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Characterisation of decideRunwda and the phase writes around it (🎯T272).
// One row per return. The source counts are locked to this table: a new
// return, phase constant, or d.phase assignment fails the test until a
// row is added and the baseline below is moved on purpose.

const (
	runwdaPhaseConstantBaseline = 4
	runwdaReturnBaseline        = 9
	runwdaPhaseAssignBaseline   = 10
)

type phaseAssign struct {
	fn  string
	rhs string
}

// runwdaPhaseConstants is the source order of the automation phase consts.
var runwdaPhaseConstants = []string{
	"AutomationAbsent",
	"AutomationStarting",
	"AutomationReady",
	"AutomationFailed",
}

// runwdaPhaseAssigns is every `d.phase =` in runwda.go, in source order.
// Composite literals that plant an initial phase are not assignments.
var runwdaPhaseAssigns = []phaseAssign{
	{"attached", "AutomationAbsent"},
	{"attached", "AutomationReady"},
	{"disappeared", "AutomationAbsent"},
	{"reappear", "AutomationAbsent"},
	{"reappear", "AutomationReady"},
	{"reappear", "AutomationStarting"},
	{"plan", "plan.Phase"},
	{"publish", "phase"},
	{"report", "AutomationReady"},
	{"report", "AutomationFailed"},
}

func TestDecideRunwdaReturns(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	later := now.Add(5 * time.Second)
	rows := []struct {
		name string
		view *runwdaView
		want *runwdaPlan
	}{
		{
			name: "no identity",
			view: &runwdaView{Now: now, DeviceUp: true, RunnerReady: true},
			want: &runwdaPlan{Phase: AutomationAbsent, Stop: true},
		},
		{
			name: "device down",
			view: &runwdaView{Now: now, HasIdentity: true, RunnerReady: true},
			want: &runwdaPlan{Phase: AutomationAbsent, Stop: true},
		},
		{
			name: "runner ready",
			view: &runwdaView{Now: now, HasIdentity: true, DeviceUp: true, RunnerReady: true, ReservedByOther: true, Attempts: 9},
			want: &runwdaPlan{Phase: AutomationReady, Stop: true},
		},
		{
			name: "reserved",
			view: &runwdaView{Now: now, HasIdentity: true, DeviceUp: true, ReservedByOther: true, Attempts: 9},
			want: &runwdaPlan{Phase: AutomationFailed, Error: runwdaReservedError, Stop: true},
		},
		{
			name: "attempts exhausted",
			view: &runwdaView{Now: now, HasIdentity: true, DeviceUp: true, Attempts: runwdaMaxAttempts, Edge: runwdaEdgeReappear},
			want: &runwdaPlan{Phase: AutomationFailed, Error: "runner did not become ready", Attempts: runwdaMaxAttempts, Stop: true},
		},
		{
			name: "initializer busy",
			view: &runwdaView{Now: now, HasIdentity: true, DeviceUp: true, InitializerBusy: true, Attempts: 1, Edge: runwdaEdgeReappear},
			want: &runwdaPlan{Phase: AutomationStarting, NextDue: now.Add(runwdaBackoff), Attempts: 1},
		},
		{
			name: "waiting for due",
			view: &runwdaView{Now: now, HasIdentity: true, DeviceUp: true, Attempts: 1, NextDue: later, Edge: runwdaEdgeReappear},
			want: &runwdaPlan{Phase: AutomationStarting, NextDue: later, Attempts: 1},
		},
		{
			name: "no reappear edge",
			view: &runwdaView{Now: now, HasIdentity: true, DeviceUp: true, Edge: runwdaEdgeNone},
			want: &runwdaPlan{Phase: AutomationAbsent, Stop: true},
		},
		{
			name: "start",
			view: &runwdaView{Now: now, HasIdentity: true, DeviceUp: true, Edge: runwdaEdgeReappear},
			want: &runwdaPlan{Start: true, Phase: AutomationStarting, NextDue: now.Add(runwdaBackoff), Attempts: 1},
		},
	}
	if len(rows) != runwdaReturnBaseline {
		t.Fatalf("decideRunwda table has %d rows; baseline is %d", len(rows), runwdaReturnBaseline)
	}
	if got := scanDecideRunwdaReturns(t); got != len(rows) {
		t.Fatalf("decideRunwda has %d returns; the table has %d rows", got, len(rows))
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			got := decideRunwda(row.view)
			if !reflect.DeepEqual(got, row.want) {
				t.Fatalf("plan %+v; want %+v", got, row.want)
			}
			// nil shares the no-identity return.
			if row.name == "no identity" {
				if got := decideRunwda(nil); !reflect.DeepEqual(got, row.want) {
					t.Fatalf("nil plan %+v; want %+v", got, row.want)
				}
			}
		})
	}
}

func TestRunwdaLifecycleCounts(t *testing.T) {
	if len(runwdaPhaseConstants) != runwdaPhaseConstantBaseline {
		t.Fatalf("phase constant table has %d rows; baseline is %d", len(runwdaPhaseConstants), runwdaPhaseConstantBaseline)
	}
	if got := scanPhaseConstants(t); !reflect.DeepEqual(got, runwdaPhaseConstants) {
		t.Fatalf("phase constants are %v; the table names %v", got, runwdaPhaseConstants)
	}
	if len(runwdaPhaseAssigns) != runwdaPhaseAssignBaseline {
		t.Fatalf("phase assignment table has %d rows; baseline is %d", len(runwdaPhaseAssigns), runwdaPhaseAssignBaseline)
	}
	if got := scanPhaseAssigns(t); !reflect.DeepEqual(got, runwdaPhaseAssigns) {
		t.Fatalf("phase assignments are %v; the table is %v", got, runwdaPhaseAssigns)
	}
	if got := scanDecideRunwdaReturns(t); got != runwdaReturnBaseline {
		t.Fatalf("decideRunwda has %d returns; baseline is %d", got, runwdaReturnBaseline)
	}
}

func parseRunwda(t *testing.T) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "runwda.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func scanPhaseConstants(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, d := range parseRunwda(t).Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for _, n := range vs.Names {
				if strings.HasPrefix(n.Name, "Automation") {
					names = append(names, n.Name)
				}
			}
		}
	}
	return names
}

func scanPhaseAssigns(t *testing.T) []phaseAssign {
	t.Helper()
	var got []phaseAssign
	for _, d := range parseRunwda(t).Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range as.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "phase" || i >= len(as.Rhs) {
					continue
				}
				got = append(got, phaseAssign{fn: fd.Name.Name, rhs: exprText(as.Rhs[i])})
			}
			return true
		})
	}
	return got
}

func scanDecideRunwdaReturns(t *testing.T) int {
	t.Helper()
	for _, d := range parseRunwda(t).Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "decideRunwda" || fd.Body == nil {
			continue
		}
		n := 0
		ast.Inspect(fd.Body, func(node ast.Node) bool {
			if _, ok := node.(*ast.ReturnStmt); ok {
				n++
			}
			return true
		})
		return n
	}
	t.Fatal("decideRunwda not found")
	return 0
}

func exprText(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprText(x.X) + "." + x.Sel.Name
	default:
		return ""
	}
}
