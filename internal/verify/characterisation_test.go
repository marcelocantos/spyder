// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Characterisation of Run.finish's status rewrite and of the run-status
// set (🎯T272). The seven statuses are the six Status* constants plus the
// untyped "running" literal newRun stores. A new Status* constant, or
// the loss of that literal, fails the count until the table and the
// baseline move together. finish's rewrite rules are not changed here.

const verifyRunStatusBaseline = 7

type verifyStatusRow struct {
	name  string
	value string
}

// verifyStatusRows is the source order of the run-status constants.
// "running" is not one of them; newRun assigns the literal.
var verifyStatusRows = []verifyStatusRow{
	{"StatusPassed", "passed"},
	{"StatusInvestigate", "investigate"},
	{"StatusFailed", "failed"},
	{"StatusAborted", "aborted"},
	{"StatusPrepared", "prepared"},
	{"StatusStaged", "staged"},
}

func TestFinishStatusRewrites(t *testing.T) {
	const cleanupYAML = `
name: finish-char
steps:
  - id: main
    type: shell
    argv: ["/bin/true"]
cleanup:
  - id: cleanup_app
    type: shell
    argv: ["/bin/true"]
`
	rows := []struct {
		name       string
		status     string
		code       int
		focus      string
		cleanup    int
		logErr     error
		wantStatus string
		wantCode   int
		wantStep   string
		wantReason string
		wantSkip   bool
	}{
		{
			name:       "passed plus cleanup failure",
			status:     StatusPassed,
			code:       ExitPassed,
			cleanup:    7,
			wantStatus: StatusInvestigate,
			wantCode:   ExitInvestigate,
			wantStep:   "cleanup_app",
			wantReason: "cleanup: cleanup_app exit 7",
		},
		{
			name:       "prepared plus cleanup failure",
			status:     StatusPrepared,
			code:       ExitPrepared,
			cleanup:    7,
			wantStatus: StatusInvestigate,
			wantCode:   ExitInvestigate,
			wantStep:   "cleanup_app",
			wantReason: "cleanup: cleanup_app exit 7",
		},
		{
			name:       "log error",
			status:     StatusPassed,
			code:       ExitPassed,
			logErr:     errors.New("disk full"),
			wantStatus: StatusFailed,
			wantCode:   ExitError,
			wantReason: "event log: disk full",
		},
		{
			name:       "verify-now skip",
			status:     StatusPassed,
			code:       ExitPassed,
			focus:      "owner_gate",
			cleanup:    7,
			wantStatus: StatusPassed,
			wantCode:   ExitPassed,
			wantSkip:   true,
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var shells int
			hub := NewHub(HubArgs{Shell: func(_ context.Context, req StepRequest) ExecResult {
				shells++
				if req.Step.ID == "cleanup_app" && row.cleanup != 0 {
					return ExecResult{Code: row.cleanup}
				}
				return ExecResult{}
			}})
			r := newRun(hub, loadWF(t, cleanupYAML), RunOpts{
				Cwd:    t.TempDir(),
				Focus:  row.focus,
				Params: map[string]string{"device": "dev"},
			})
			if err := os.MkdirAll(r.reportDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if row.logErr != nil {
				r.logErr = row.logErr
			}
			r.finish(row.status, row.code, "", "")
			if r.status != row.wantStatus || r.exitCode != row.wantCode {
				t.Fatalf("status=%s code=%d reason=%q; want %s code %d", r.status, r.exitCode, r.failedReason, row.wantStatus, row.wantCode)
			}
			if r.result.Status != row.wantStatus || r.result.ExitCode != row.wantCode {
				t.Fatalf("result status=%s code=%d", r.result.Status, r.result.ExitCode)
			}
			if r.failedReason != row.wantReason || r.result.FailedReason != row.wantReason {
				t.Fatalf("reason %q result %q; want %q", r.failedReason, r.result.FailedReason, row.wantReason)
			}
			if row.wantStep != "" && (r.failedID != row.wantStep || r.result.FailedStepID != row.wantStep) {
				t.Fatalf("failed step %q result %q; want %q", r.failedID, r.result.FailedStepID, row.wantStep)
			}
			if row.wantSkip {
				if shells != 0 {
					t.Fatalf("verify-now ran cleanup %d times", shells)
				}
				if r.stepStatus["cleanup_app"] != StepSkipped {
					t.Fatalf("cleanup step status %q; want skipped", r.stepStatus["cleanup_app"])
				}
				if !strings.Contains(strings.Join(r.logs, "\n"), "cleanup skipped") {
					t.Fatalf("logs %q; want the verify-now skip line", r.logs)
				}
				return
			}
			if shells != 1 {
				t.Fatalf("cleanup ran %d times; want 1", shells)
			}
		})
	}
}

func TestVerifyRunStatusCount(t *testing.T) {
	if len(verifyStatusRows) != verifyRunStatusBaseline-1 {
		t.Fatalf("named status table has %d rows; baseline keeps %d named constants", len(verifyStatusRows), verifyRunStatusBaseline-1)
	}
	if got := scanVerifyStatusConsts(t); !reflect.DeepEqual(got, verifyStatusRows) {
		t.Fatalf("Status constants are %v; the table is %v", got, verifyStatusRows)
	}
	if !newRunAssignsRunningLiteral(t) {
		t.Fatal(`newRun does not assign the untyped "running" literal to status`)
	}
	if len(verifyStatusRows)+1 != verifyRunStatusBaseline {
		t.Fatalf("run statuses %d; baseline is %d", len(verifyStatusRows)+1, verifyRunStatusBaseline)
	}
}

func scanVerifyStatusConsts(t *testing.T) []verifyStatusRow {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "status.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var rows []verifyStatusRow
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if !strings.HasPrefix(n.Name, "Status") {
					continue
				}
				if i >= len(vs.Values) {
					t.Fatalf("%s has no value", n.Name)
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("%s is not a string literal", n.Name)
				}
				v, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				rows = append(rows, verifyStatusRow{name: n.Name, value: v})
			}
		}
	}
	return rows
}

func newRunAssignsRunningLiteral(t *testing.T) bool {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "engine.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "newRun" || fd.Body == nil {
			continue
		}
		found := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			kv, ok := n.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "status" {
				return true
			}
			lit, ok := kv.Value.(*ast.BasicLit)
			if ok && lit.Kind == token.STRING && lit.Value == `"running"` {
				found = true
			}
			return true
		})
		return found
	}
	t.Fatal("newRun not found")
	return false
}
