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
	"path/filepath"
	"testing"
)

// TestRatchet_FinishRewrite records the status rewrite in Run.finish.
// Cleanup failure rewrites passed and prepared to investigate. A log
// error rewrites whatever that produced to failed. Verify Now skips
// cleanup. failed is outside the rewrite set and stays failed.
func TestRatchet_FinishRewrite(t *testing.T) {
	t.Run("passed_plus_cleanup_failure", func(t *testing.T) {
		r, calls := finishFixture(t, "", 7)
		r.finish("passed", 0, "", "")
		assertFinish(t, r, "investigate", 2, "cleanup_app", "cleanup: cleanup_app exit 7", *calls, 1)
	})
	t.Run("prepared_plus_cleanup_failure", func(t *testing.T) {
		r, calls := finishFixture(t, "", 7)
		r.finish("prepared", 4, "", "")
		assertFinish(t, r, "investigate", 2, "cleanup_app", "cleanup: cleanup_app exit 7", *calls, 1)
	})
	t.Run("passed_plus_cleanup_ok", func(t *testing.T) {
		r, calls := finishFixture(t, "", 0)
		r.finish("passed", 0, "", "")
		assertFinish(t, r, "passed", 0, "", "", *calls, 1)
	})
	t.Run("prepared_plus_cleanup_ok", func(t *testing.T) {
		r, calls := finishFixture(t, "", 0)
		r.finish("prepared", 4, "", "")
		assertFinish(t, r, "prepared", 4, "", "", *calls, 1)
	})
	t.Run("failed_plus_cleanup_failure", func(t *testing.T) {
		r, calls := finishFixture(t, "", 7)
		r.finish("failed", 1, "step blew", "check")
		assertFinish(t, r, "failed", 1, "check", "step blew; cleanup: cleanup_app exit 7", *calls, 1)
	})
	t.Run("log_error", func(t *testing.T) {
		r, calls := finishFixture(t, "", 0)
		r.logErr = errors.New("disk full")
		r.finish("passed", 0, "", "")
		assertFinish(t, r, "failed", 1, "", "event log: disk full", *calls, 1)
	})
	t.Run("verify_now_skip", func(t *testing.T) {
		r, calls := finishFixture(t, "gate-1", 7)
		r.finish("passed", 0, "", "")
		assertFinish(t, r, "passed", 0, "", "", *calls, 0)
		if got := r.stepStatus["cleanup_app"]; got != "skipped" {
			t.Fatalf("cleanup step status %q; want skipped", got)
		}
	})
}

func assertFinish(t *testing.T, r *Run, status string, code int, stepID, reason string, calls, wantCalls int) {
	t.Helper()
	if r.status != status || r.exitCode != code || r.failedID != stepID || r.failedReason != reason || calls != wantCalls {
		t.Fatalf("status=%s code=%d step=%q reason=%q shell=%d; want status=%s code=%d step=%q reason=%q shell=%d",
			r.status, r.exitCode, r.failedID, r.failedReason, calls, status, code, stepID, reason, wantCalls)
	}
}

func finishFixture(t *testing.T, focus string, cleanupCode int) (*Run, *int) {
	t.Helper()
	dir := t.TempDir()
	report := filepath.Join(dir, "report")
	if err := os.MkdirAll(report, 0o755); err != nil {
		t.Fatal(err)
	}
	var calls int
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sec := 1.0
	r := &Run{
		hub: &Hub{
			pool: newPool(1),
			shell: func(context.Context, StepRequest) ExecResult {
				calls++
				return ExecResult{Code: cleanupCode}
			},
			live: map[chan struct{}]struct{}{},
		},
		wf: &Workflow{
			Name: "ratchet",
			Raw:  []byte("name: ratchet\n"),
			Cleanup: []Step{{
				ID:         "cleanup_app",
				Type:       KindShell,
				Command:    "true",
				TimeoutSec: &sec,
			}},
		},
		cwd:        dir,
		params:     map[string]string{},
		focus:      focus,
		ctx:        ctx,
		cancel:     cancel,
		okIDs:      map[string]bool{},
		skipIDs:    map[string]bool{},
		passed:     map[string]bool{},
		deferred:   map[string]bool{},
		stepStatus: map[string]string{},
		reportDir:  report,
		status:     "running",
		appraisals: map[string]*Appraisal{},
		reviews:    map[string]*OwnerReview{},
	}
	return r, &calls
}

// TestRatchet_VerifyStatusCounts locks the six named run statuses plus the
// untyped "running" literal newRun stores.
func TestRatchet_VerifyStatusCounts(t *testing.T) {
	fset := token.NewFileSet()
	statusFile, err := parser.ParseFile(fset, "status.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, decl := range statusFile.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if len(name.Name) < len("Status") || name.Name[:len("Status")] != "Status" {
					continue
				}
				if i >= len(vs.Values) {
					t.Fatalf("%s has no literal value", name.Name)
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("%s is not a string literal", name.Name)
				}
				if lit.Value == `"running"` {
					t.Fatalf("running is a Status constant; the ratchet still expects the untyped literal")
				}
				got[lit.Value] = true
			}
		}
	}
	engine, err := parser.ParseFile(fset, "engine.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	literal := false
	ast.Inspect(engine, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "newRun" {
			return true
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			kv, ok := n.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			key, ok := kv.Key.(*ast.Ident)
			lit, okLit := kv.Value.(*ast.BasicLit)
			if ok && okLit && key.Name == "status" && lit.Value == `"running"` {
				literal = true
			}
			return true
		})
		return false
	})
	if !literal {
		t.Fatal(`newRun does not set status to the literal "running"`)
	}
	got[`"running"`] = true
	want := []string{
		`"aborted"`, `"failed"`, `"investigate"`, `"passed"`, `"prepared"`, `"running"`, `"staged"`,
	}
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	sortStrings(keys)
	if len(keys) != len(want) {
		t.Fatalf("verify run statuses %v; want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("verify run statuses %v; want %v", keys, want)
		}
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
