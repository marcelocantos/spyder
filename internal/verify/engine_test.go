// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func loadWF(t *testing.T, yaml string) *Workflow {
	t.Helper()
	wf, err := Load([]byte(yaml))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return wf
}

func runWF(t *testing.T, hub *Hub, yaml string, cwd string, answers map[string]Answer) Result {
	t.Helper()
	if hub == nil {
		hub = NewHub(HubArgs{})
	}
	if cwd == "" {
		cwd = t.TempDir()
	}
	wf := loadWF(t, yaml)
	run, err := hub.Start(context.Background(), StartArgs{
		Workflow: wf,
		Cwd:      cwd,
		Answers:  answers,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return run.Wait()
}

func TestModelRejectionBlocksOwnerGateAndRunsCleanup(t *testing.T) {
	var cleaned atomic.Int32
	hub := NewHub(HubArgs{
		Model: func(_ context.Context, req StepRequest) ExecResult {
			if req.Step.Prompt != "Review the current state" || req.Step.Accept != "PASS" {
				t.Fatalf("model step was not parsed: %+v", req.Step)
			}
			return ExecResult{Code: 1, Output: "model response did not match accept: FAIL"}
		},
		Shell: func(_ context.Context, req StepRequest) ExecResult {
			if req.Step.ID == "stop_app" {
				cleaned.Add(1)
			}
			return ExecResult{}
		},
	})
	result := runWF(t, hub, `
name: model-review
steps:
  - id: review
    type: model
    prompt: Review the current state
    model:
      purpose: analysis
      quality: standard
    accept: PASS
  - id: owner
    type: human_gate
    requires: [review]
    prompt: Is it right?
    choices:
      - id: pass
        label: Yes
cleanup:
  - id: stop_app
    type: shell
    argv: [/usr/bin/true]
`, "", nil)
	if result.Status != StatusInvestigate || cleaned.Load() != 1 {
		t.Fatalf("status=%s cleanup=%d", result.Status, cleaned.Load())
	}
	for _, step := range result.Steps {
		if step.StepID == "owner" && step.Status == StepOK {
			t.Fatalf("owner gate opened after model rejection: %+v", result.Steps)
		}
	}
}

func TestUnattendedDefersOwnerGateAndContinuesAutomation(t *testing.T) {
	var before, stage, model, after, cleaned atomic.Int32
	hub := NewHub(HubArgs{Shell: func(_ context.Context, req StepRequest) ExecResult {
		switch req.Step.ID {
		case "before_owner":
			before.Add(1)
		case "after_owner":
			after.Add(1)
		case "stop_app":
			cleaned.Add(1)
		}
		return ExecResult{}
	}, Script: func(_ context.Context, _ StepRequest) ExecResult {
		stage.Add(1)
		return ExecResult{}
	}, Model: func(_ context.Context, _ StepRequest) ExecResult {
		model.Add(1)
		return ExecResult{}
	}})
	cwd := t.TempDir()
	wf := loadWF(t, `
name: unattended-test
steps:
  - id: before_owner
    type: shell
    argv: [/usr/bin/true]
  - id: stage
    type: spyder_script
    requires: [before_owner]
    script: stage.star
  - id: review
    type: model
    requires: [stage]
    prompt: Inspect the screen
    model: {purpose: analysis, quality: standard}
    accept: PASS
  - id: owner
    type: human_gate
    requires: [review]
    prompt: Is it right?
    choices:
      - id: pass
        label: Yes
  - id: after_owner
    type: shell
    requires: [owner]
    review_replay: true
    argv: [/usr/bin/true]
cleanup:
  - id: stop_app
    type: shell
    argv: [/usr/bin/true]
`)
	run, err := hub.Start(context.Background(), StartArgs{Workflow: wf, Cwd: cwd, DeferHumanGates: true})
	if err != nil {
		t.Fatal(err)
	}
	res := run.Wait()
	if res.Status != StatusPrepared || res.ExitCode != ExitPrepared || !res.Unattended || after.Load() != 1 || cleaned.Load() != 1 {
		t.Fatalf("unexpected result: status=%s exit=%d unattended=%v after=%d cleanup=%d", res.Status, res.ExitCode, res.Unattended, after.Load(), cleaned.Load())
	}
	if len(res.Steps) != 6 || res.Steps[3].Status != StepDeferred || res.Steps[3].ChoiceID != "" {
		t.Fatalf("owner gate was not deferred: %+v", res.Steps)
	}
	rec := LoadRecord(cwd, wf.Name)
	if rec == nil || len(rec.Deferred) != 1 || rec.Deferred[0] != "owner" || len(rec.Passed) != 4 || rec.DefinitionSHA256 == "" {
		t.Fatalf("resume record: %+v", rec)
	}
	for _, id := range rec.Passed {
		if id == "owner" {
			t.Fatal("owner gate recorded as passed")
		}
	}
	data, err := os.ReadFile(filepath.Join(res.ReportDir, "report.json"))
	if err != nil || !bytes.Contains(data, []byte(`"status": "deferred"`)) {
		t.Fatalf("saved report: %v %s", err, data)
	}
	if _, err := hub.Start(context.Background(), StartArgs{Workflow: loadWF(t, "name: unattended-test\nsteps:\n  - id: owner\n    type: human_gate\n    prompt: Wrong\n    choices: [{id: pass, label: Yes}]\n"), Cwd: cwd, ReviewDeferred: true}); err == nil {
		t.Fatal("review accepted a changed workflow")
	}
	replay, err := hub.Start(context.Background(), StartArgs{Workflow: wf, Cwd: cwd, ReviewDeferred: true, Answers: map[string]Answer{"owner": {ChoiceID: "pass"}}})
	if err != nil {
		t.Fatal(err)
	}
	reviewed := replay.Wait()
	if reviewed.Status != StatusPassed || before.Load() != 1 || stage.Load() != 2 || model.Load() != 2 || after.Load() != 2 || cleaned.Load() != 2 {
		t.Fatalf("review replay: status=%s before=%d stage=%d model=%d after=%d cleanup=%d", reviewed.Status, before.Load(), stage.Load(), model.Load(), after.Load(), cleaned.Load())
	}
	if record := LoadRecord(cwd, wf.Name); record == nil || len(record.Deferred) != 0 {
		t.Fatalf("review did not clear deferred gates: %+v", record)
	}
}

func TestRunPreservesDefinitionBeforeCompletion(t *testing.T) {
	hub := NewHub(HubArgs{})
	cwd := t.TempDir()
	original := []byte("name: original\nparams:\n  device: iPad\nsteps:\n  - id: owner\n    type: human_gate\n    prompt: Check ${device}\n    choices:\n      - id: pass\n        label: Pass\n")
	source := filepath.Join(cwd, "source.yaml")
	if err := os.WriteFile(source, original, 0o644); err != nil {
		t.Fatal(err)
	}
	wf, err := LoadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	run, err := hub.Start(context.Background(), StartArgs{Workflow: wf, WorkflowPath: source, Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("name: changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(run.reportDir, "workflow.yaml"))
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("saved workflow: err=%v content=%q", err, got)
	}
	params, err := os.ReadFile(filepath.Join(run.reportDir, "params.json"))
	if err != nil || !strings.Contains(string(params), `"device": "iPad"`) {
		t.Fatalf("saved parameters: err=%v content=%q", err, params)
	}
	if _, err := os.Stat(filepath.Join(run.reportDir, "report.json")); !os.IsNotExist(err) {
		t.Fatalf("final report exists before owner answered: %v", err)
	}
	if err := hub.Abort(run.ID, "test complete"); err != nil {
		t.Fatal(err)
	}
	result := run.Wait()
	if _, err := os.Stat(filepath.Join(result.ReportDir, "report.json")); err != nil {
		t.Fatalf("final report missing after abort: %v", err)
	}
}

func TestCleanupRunsOnPassFailureAndAbort(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mainCode   int
		wantStatus string
	}{
		{name: "pass", wantStatus: StatusPassed},
		{name: "failure", mainCode: 1, wantStatus: StatusInvestigate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cleaned atomic.Int32
			hub := NewHub(HubArgs{Shell: func(_ context.Context, req StepRequest) ExecResult {
				if req.Step.ID == "cleanup_app" {
					cleaned.Add(1)
					return ExecResult{}
				}
				return ExecResult{Code: tc.mainCode}
			}})
			res := runWF(t, hub, `
name: cleanup-test
steps:
  - id: main
    type: shell
    argv: ["/bin/true"]
cleanup:
  - id: cleanup_app
    type: shell
    argv: ["/bin/true"]
`, "", nil)
			if res.Status != tc.wantStatus || cleaned.Load() != 1 {
				t.Fatalf("status=%s cleanup calls=%d", res.Status, cleaned.Load())
			}
			if len(res.Steps) < 2 || res.Steps[len(res.Steps)-1].StepID != "cleanup_app" {
				t.Fatalf("cleanup missing from result: %+v", res.Steps)
			}
		})
	}

	started := make(chan struct{})
	var cleaned atomic.Int32
	hub := NewHub(HubArgs{Shell: func(ctx context.Context, req StepRequest) ExecResult {
		if req.Step.ID == "cleanup_app" {
			cleaned.Add(1)
			return ExecResult{}
		}
		close(started)
		<-ctx.Done()
		return ExecResult{Code: 124, TimedOut: true}
	}})
	wf := loadWF(t, `
name: abort-cleanup
steps:
  - id: main
    type: shell
    argv: ["/bin/true"]
cleanup:
  - id: cleanup_app
    type: shell
    argv: ["/bin/true"]
`)
	run, err := hub.Start(context.Background(), StartArgs{Workflow: wf, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if err := hub.Abort(run.ID, "owner stopped run"); err != nil {
		t.Fatal(err)
	}
	res := run.Wait()
	if res.Status != StatusAborted || cleaned.Load() != 1 || !strings.Contains(res.FailedReason, "owner stopped run") {
		t.Fatalf("status=%s reason=%q cleanup calls=%d", res.Status, res.FailedReason, cleaned.Load())
	}
}

func TestIdleTimeoutStopsWaitingGateAndRunsCleanup(t *testing.T) {
	var cleaned atomic.Int32
	hub := NewHub(HubArgs{Shell: func(_ context.Context, req StepRequest) ExecResult {
		if req.Step.ID == "cleanup_app" {
			cleaned.Add(1)
		}
		return ExecResult{}
	}})
	res := runWF(t, hub, `
name: idle-gate
idle_timeout_sec: 0.05
steps:
  - id: ask
    type: human_gate
    prompt: Look
    choices:
      - id: pass
        label: Yes
cleanup:
  - id: cleanup_app
    type: shell
    argv: ["/bin/true"]
`, "", nil)
	if res.Status != StatusInvestigate || cleaned.Load() != 1 || !strings.Contains(res.FailedReason, "no progress") {
		t.Fatalf("status=%s reason=%q cleanup calls=%d", res.Status, res.FailedReason, cleaned.Load())
	}
}

func TestIdleTimeoutStopsSilentCommandAndRunsCleanup(t *testing.T) {
	var cleaned atomic.Int32
	hub := NewHub(HubArgs{Shell: func(ctx context.Context, req StepRequest) ExecResult {
		if req.Step.ID == "cleanup_app" {
			cleaned.Add(1)
			return ExecResult{}
		}
		<-ctx.Done()
		return ExecResult{Code: 124, TimedOut: true}
	}})
	res := runWF(t, hub, `
name: idle-command
idle_timeout_sec: 0.05
steps:
  - id: main
    type: shell
    argv: ["/bin/true"]
cleanup:
  - id: cleanup_app
    type: shell
    argv: ["/bin/true"]
`, "", nil)
	if res.Status != StatusInvestigate || cleaned.Load() != 1 || !strings.Contains(res.FailedReason, "no progress") {
		t.Fatalf("status=%s reason=%q cleanup calls=%d", res.Status, res.FailedReason, cleaned.Load())
	}
}

func TestCommandOutputKeepsIdleRunAlive(t *testing.T) {
	// The idle budget is far above the emit interval so a loaded machine
	// can delay an emit by hundreds of ms; the command keeps emitting for
	// longer than the budget, which is what makes this a test of output
	// resetting the idle clock. The loop measures that span itself.
	const (
		idleBudget   = time.Second
		emitInterval = 25 * time.Millisecond
	)
	hub := NewHub(HubArgs{Shell: func(_ context.Context, req StepRequest) ExecResult {
		if req.Step.ID == "main" {
			begun := time.Now()
			for time.Since(begun) < idleBudget+idleBudget/2 {
				time.Sleep(emitInterval)
				req.Emit("working")
			}
		}
		return ExecResult{}
	}})
	res := runWF(t, hub, `
name: active-command
idle_timeout_sec: 1
steps:
  - id: main
    type: shell
    argv: ["/bin/true"]
cleanup:
  - id: cleanup_app
    type: shell
    argv: ["/bin/true"]
`, "", nil)
	if res.Status != StatusPassed {
		t.Fatalf("status=%s reason=%q", res.Status, res.FailedReason)
	}
}

func TestCleanupFailureCannotPass(t *testing.T) {
	hub := NewHub(HubArgs{Shell: func(_ context.Context, req StepRequest) ExecResult {
		if req.Step.ID == "cleanup_app" {
			return ExecResult{Code: 7}
		}
		return ExecResult{}
	}})
	res := runWF(t, hub, `
name: cleanup-failure
steps:
  - id: main
    type: shell
    argv: ["/bin/true"]
cleanup:
  - id: cleanup_app
    type: shell
    argv: ["/bin/false"]
`, "", nil)
	if res.Status != StatusInvestigate || res.FailedStepID != "cleanup_app" || !strings.Contains(res.FailedReason, "cleanup_app exit 7") {
		t.Fatalf("status=%s step=%s reason=%q", res.Status, res.FailedStepID, res.FailedReason)
	}
}

func TestValidate_UnknownGroup(t *testing.T) {
	_, err := Load([]byte(`
name: sample
groups:
  - id: phone
    label: Phone
steps:
  - id: a
    type: shell
    group: missing
    argv: ["/usr/bin/true"]
`))
	if err == nil || !strings.Contains(err.Error(), "unknown group") {
		t.Fatalf("want unknown group, got %v", err)
	}
}

func TestValidate_CleanupIsOutsideStepGraph(t *testing.T) {
	_, err := Load([]byte(`
name: sample
steps:
  - id: main
    type: shell
    argv: ["/bin/true"]
    requires: [stop_game]
cleanup:
  - id: stop_game
    type: shell
    argv: ["/bin/true"]
`))
	if err == nil || !strings.Contains(err.Error(), "requires unknown step stop_game") {
		t.Fatalf("want cleanup dependency rejected, got %v", err)
	}
}

func TestValidate_RequiresCycle(t *testing.T) {
	_, err := Load([]byte(`
name: sample
steps:
  - id: a
    type: shell
    argv: ["/usr/bin/true"]
    requires: ["a"]
`))
	if err == nil || !strings.Contains(err.Error(), "requires cycle") {
		t.Fatalf("want requires cycle, got %v", err)
	}
}

func TestValidate_GroupParentCycle(t *testing.T) {
	_, err := Load([]byte(`
name: sample
groups:
  - id: a
    parent: b
  - id: b
    parent: a
steps:
  - id: s
    type: shell
    argv: ["/usr/bin/true"]
`))
	if err == nil || !strings.Contains(err.Error(), "group parent cycle") {
		t.Fatalf("want group parent cycle, got %v", err)
	}
}

func TestIndependentLeavesRunInParallel(t *testing.T) {
	// A rendezvous instead of a stopwatch: each leaf announces itself and
	// then waits for the other to have started. A serial engine never
	// starts the second leaf while the first waits, so it fails at the
	// bound; a parallel engine passes however slowly the machine runs.
	const rendezvousBound = 60 * time.Second
	var started sync.WaitGroup
	started.Add(2)
	both := make(chan struct{})
	go func() { started.Wait(); close(both) }()
	hub := NewHub(HubArgs{Shell: func(_ context.Context, req StepRequest) ExecResult {
		started.Done()
		select {
		case <-both:
			return ExecResult{}
		case <-time.After(rendezvousBound):
			return ExecResult{Code: 1, Output: "the other leaf never started: leaves ran serially"}
		}
	}})
	res := runWF(t, hub, `
name: sample
steps:
  - id: a
    type: shell
    argv: ["/bin/true"]
  - id: b
    type: shell
    argv: ["/bin/true"]
`, "", nil)
	if res.ExitCode != 0 || res.Status != StatusPassed {
		t.Fatalf("status=%s code=%d reason=%s", res.Status, res.ExitCode, res.FailedReason)
	}
}

func TestMutexSerializes(t *testing.T) {
	started := time.Now()
	res := runWF(t, nil, `
name: sample
steps:
  - id: a
    type: shell
    mutex: unity
    argv: ["/bin/sleep", "0.3"]
  - id: b
    type: shell
    mutex: unity
    argv: ["/bin/sleep", "0.3"]
`, "", nil)
	if res.ExitCode != 0 {
		t.Fatalf("code=%d reason=%s", res.ExitCode, res.FailedReason)
	}
	if elapsed := time.Since(started); elapsed < 550*time.Millisecond {
		t.Fatalf("mutex steps took %s; want serialized (>=550ms)", elapsed)
	}
}

func TestStatusBlockOnPass(t *testing.T) {
	res := runWF(t, nil, `
name: sample
params:
  device: handset
steps:
  - id: hello
    type: shell
    argv: ["/bin/echo", "hello"]
  - id: ask
    type: human_gate
    prompt: Look
    choices:
      - id: pass
        label: Yes
`, "", map[string]Answer{"ask": {ChoiceID: "pass"}})
	if res.ExitCode != 0 {
		t.Fatalf("code=%d %s", res.ExitCode, res.FailedReason)
	}
	block := res.StatusBlock
	for _, want := range []string{
		"======== STATUS passed ========",
		"workflow: sample",
		"device: handset",
		"hello  ok",
		"ask  ok",
		"choice=pass",
		"======== END STATUS ========",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("STATUS missing %q\n%s", want, block)
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(block), "======== END STATUS ========") {
		t.Errorf("STATUS does not end with END STATUS:\n%s", block)
	}
}

func TestPassKeepsRecordSoNextRunSkips(t *testing.T) {
	cwd := t.TempDir()
	marker := filepath.Join(cwd, "prep.log")
	yaml := `
name: resume-sample
steps:
  - id: prep
    type: shell
    argv: ["/bin/sh", "-c", "echo prep >> ` + marker + `"]
`
	hub := NewHub(HubArgs{})
	res1 := runWF(t, hub, yaml, cwd, nil)
	if res1.ExitCode != 0 {
		t.Fatalf("first: %s", res1.FailedReason)
	}
	res2 := runWF(t, hub, yaml, cwd, nil)
	if res2.ExitCode != 0 {
		t.Fatalf("second: %s", res2.FailedReason)
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), "prep") != 1 {
		t.Fatalf("prep ran %d times; pass should keep the record", strings.Count(string(b), "prep"))
	}
}

func TestAlwaysRunRepeatsDeployAndItsPassedDescendants(t *testing.T) {
	cwd := t.TempDir()
	marker := filepath.Join(cwd, "steps.log")
	yaml := `
name: fresh-deploy
steps:
  - id: preflight
    type: shell
    argv: ["/bin/sh", "-c", "echo preflight >> ` + marker + `"]
  - id: deploy
    type: shell
    requires: [preflight]
    always_run: true
    argv: ["/bin/sh", "-c", "echo deploy >> ` + marker + `"]
  - id: visual_check
    type: shell
    requires: [deploy]
    argv: ["/bin/sh", "-c", "echo visual_check >> ` + marker + `"]
`
	hub := NewHub(HubArgs{})
	for i := 0; i < 2; i++ {
		if res := runWF(t, hub, yaml, cwd, nil); res.ExitCode != 0 {
			t.Fatalf("run %d: %s", i+1, res.FailedReason)
		}
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	for step, want := range map[string]int{"preflight": 1, "deploy": 2, "visual_check": 2} {
		if got := strings.Count(string(b), step+"\n"); got != want {
			t.Errorf("%s ran %d times; want %d", step, got, want)
		}
	}
}

func TestDeleteRecordReruns(t *testing.T) {
	cwd := t.TempDir()
	marker := filepath.Join(cwd, "prep.log")
	yaml := `
name: resume-sample
steps:
  - id: prep
    type: shell
    argv: ["/bin/sh", "-c", "echo prep >> ` + marker + `"]
  - id: boom
    type: shell
    requires: ["prep"]
    argv: ["/usr/bin/false"]
`
	hub := NewHub(HubArgs{})
	if res := runWF(t, hub, yaml, cwd, nil); res.ExitCode != ExitInvestigate {
		t.Fatalf("first code=%d", res.ExitCode)
	}
	path := ResumePath(cwd, "resume-sample")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("pass record missing: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if res := runWF(t, hub, yaml, cwd, nil); res.ExitCode != ExitInvestigate {
		t.Fatalf("second code=%d", res.ExitCode)
	}
	b, _ := os.ReadFile(marker)
	if strings.Count(string(b), "prep") != 2 {
		t.Fatalf("after delete, prep ran %d times; want 2", strings.Count(string(b), "prep"))
	}
}

func TestResumeSkipsPassedAndRetriesFailure(t *testing.T) {
	cwd := t.TempDir()
	marker := filepath.Join(cwd, "prep.log")
	yaml := `
name: resume-sample
steps:
  - id: prep
    type: shell
    argv: ["/bin/sh", "-c", "echo prep >> ` + marker + `"]
  - id: boom
    type: shell
    requires: ["prep"]
    argv: ["/usr/bin/false"]
`
	hub := NewHub(HubArgs{})
	runWF(t, hub, yaml, cwd, nil)
	runWF(t, hub, yaml, cwd, nil)
	b, _ := os.ReadFile(marker)
	if strings.Count(string(b), "prep") != 1 {
		t.Fatalf("prep ran %d times; want skip on resume", strings.Count(string(b), "prep"))
	}
}

func TestRestageSpyderScriptRequiredByFailedGate(t *testing.T) {
	cwd := t.TempDir()
	var stages atomic.Int32
	hub := NewHub(HubArgs{
		Script: func(ctx context.Context, req StepRequest) ExecResult {
			stages.Add(1)
			return ExecResult{Code: 0}
		},
	})
	yaml := `
name: resume-sample
steps:
  - id: prep
    type: shell
    argv: ["/usr/bin/true"]
  - id: stage
    type: spyder_script
    script: recipe.star
    requires: ["prep"]
  - id: ask
    type: human_gate
    requires: ["stage"]
    prompt: Look
    choices:
      - id: pass
        label: Yes
      - id: fail
        label: No
        outcome: investigate
`
	ans := map[string]Answer{"ask": {ChoiceID: "fail"}}
	if res := runWF(t, hub, yaml, cwd, ans); res.ExitCode != ExitInvestigate {
		t.Fatalf("first: %d %s", res.ExitCode, res.FailedReason)
	}
	if res := runWF(t, hub, yaml, cwd, ans); res.ExitCode != ExitInvestigate {
		t.Fatalf("second: %d %s", res.ExitCode, res.FailedReason)
	}
	if stages.Load() != 2 {
		t.Fatalf("stage ran %d times; want restage on failed gate (2)", stages.Load())
	}
}

func TestHumanGateLockAcrossTwoGraphs(t *testing.T) {
	// graph-b's command step blocks until the test releases it, so "B is
	// working while A holds the human lock" is a state the test holds open,
	// not a window it races against a sleep.
	workEntered := make(chan struct{})
	releaseWork := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWork) }) }
	t.Cleanup(release)
	hub := NewHub(HubArgs{Shell: func(ctx context.Context, req StepRequest) ExecResult {
		if req.Step.ID == "work" {
			close(workEntered)
			select {
			case <-releaseWork:
			case <-ctx.Done():
			}
		}
		return ExecResult{}
	}})
	cwd := t.TempDir()
	const eventBound = 60 * time.Second

	wfA := loadWF(t, `
name: graph-a
steps:
  - id: gate-a
    type: human_gate
    prompt: A
    choices:
      - id: pass
        label: Yes
`)
	wfB := loadWF(t, `
name: graph-b
steps:
  - id: work
    type: shell
    argv: ["/bin/true"]
  - id: gate-b
    type: human_gate
    requires: ["work"]
    prompt: B
    choices:
      - id: pass
        label: Yes
`)

	runA, err := hub.Start(context.Background(), StartArgs{Workflow: wfA, Cwd: cwd + "/a"})
	if err != nil {
		t.Fatal(err)
	}
	runB, err := hub.Start(context.Background(), StartArgs{Workflow: wfB, Cwd: cwd + "/b"})
	if err != nil {
		t.Fatal(err)
	}

	// A's gate is answerable once the run has registered it as in flight;
	// the step status flips to running slightly earlier.
	if !waitFor(eventBound, func() bool {
		g := runA.view().Gate
		return g != nil && g.StepID == "gate-a"
	}) {
		t.Fatal("timed out waiting for graph-a's human_gate to be in flight")
	}
	select {
	case <-workEntered:
	case <-time.After(eventBound):
		t.Fatal("timed out waiting for graph-b's command step to start")
	}
	if holder, ok := hub.pool.holding(resourceKeyHuman); !ok || holder != runA.ID {
		t.Fatalf("human_gate holder = %q ok=%v; want run A %s", holder, ok, runA.ID)
	}
	// Let B's command step finish, then check its gate still waits on A's
	// lock. A gate that wrongly started would do so right after the step.
	release()
	if !waitFor(eventBound, func() bool {
		for _, v := range hub.Snapshot().Runs {
			if v.RunID != runB.ID {
				continue
			}
			for _, st := range v.Steps {
				if st.ID == "work" && st.Status == StepOK {
					return true
				}
			}
		}
		return false
	}) {
		t.Fatal("graph-b's command step did not finish")
	}
	if g := runB.view().Gate; g != nil {
		t.Fatalf("graph-b human_gate %s started while graph-a still holds the lock", g.StepID)
	}

	if err := hub.Answer(runA.ID, "gate-a", Answer{ChoiceID: "pass"}); err != nil {
		t.Fatalf("answer A: %v", err)
	}
	resA := runA.Wait()
	if resA.ExitCode != 0 {
		t.Fatalf("A: %s %s", resA.Status, resA.FailedReason)
	}

	if !waitFor(eventBound, func() bool {
		g := runB.view().Gate
		return g != nil && g.StepID == "gate-b"
	}) {
		t.Fatal("graph-b's human_gate never started after graph-a released the lock")
	}
	if err := hub.Answer(runB.ID, "gate-b", Answer{ChoiceID: "pass"}); err != nil {
		t.Fatalf("answer B: %v", err)
	}
	resB := runB.Wait()
	if resB.ExitCode != 0 {
		t.Fatalf("B: %s %s", resB.Status, resB.FailedReason)
	}
}

func TestPackageHasNoProductNames(t *testing.T) {
	banned := []string{"minicades", "stockcar", "stock car", "stock-car", "nascar", "s24", "halloween", "jevons"}
	root := "."
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, ".md") {
			continue
		}
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		lower := strings.ToLower(string(b))
		for _, w := range banned {
			if strings.Contains(lower, w) {
				t.Errorf("%s names product %q", name, w)
			}
		}
	}
}

func TestShotWrittenToArtifactsAppearsOnStatus(t *testing.T) {
	cwd := t.TempDir()
	seed := writeSeedPNG(t, filepath.Join(cwd, "seed.png"))
	hub := NewHub(HubArgs{})
	wf := loadWF(t, `
name: shot-sample
steps:
  - id: snap
    type: shell
    command: cp seed.png "$SPYDER_VERIFY_ARTIFACT_DIR/screenshots/live.png"
  - id: ask
    type: human_gate
    requires: ["snap"]
    prompt: Look
    choices:
      - id: pass
        label: Yes
`)
	run, err := hub.Start(context.Background(), StartArgs{Workflow: wf, Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	var view RunView
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		view = run.view()
		if view.Screenshot != "" && view.Gate != nil && view.Gate.StepID == "ask" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if view.Gate == nil || view.Gate.StepID != "ask" {
		t.Fatalf("gate never opened; status=%s shot=%q", view.Status, view.Screenshot)
	}
	assertShotURI(t, view.Screenshot, seed)
	assertShotURI(t, view.Gate.Screenshot, seed)
	if err := hub.Answer(run.ID, "ask", Answer{ChoiceID: "pass"}); err != nil {
		t.Fatal(err)
	}
	if res := run.Wait(); res.ExitCode != 0 {
		t.Fatalf("exit %d %s", res.ExitCode, res.FailedReason)
	}
}

func writeSeedPNG(t *testing.T, path string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	img.Set(0, 0, color.RGBA{R: 0x11, G: 0x22, B: 0x33, A: 0xff})
	img.Set(1, 2, color.RGBA{R: 0xaa, G: 0xbb, B: 0xcc, A: 0xff})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertShotURI(t *testing.T, uri string, seed []byte) {
	t.Helper()
	const prefix = "data:image/png;base64,"
	if !strings.HasPrefix(uri, prefix) {
		t.Fatalf("screenshot %q is not a png data URI", uri)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(uri, prefix))
	if err != nil {
		t.Fatalf("decode screenshot: %v", err)
	}
	if !bytes.Equal(raw, seed) {
		t.Fatalf("screenshot bytes (%d) do not match the PNG the shell wrote (%d)", len(raw), len(seed))
	}
}

// waitFor polls cond until it holds or d passes; d is an upper bound on an
// event, not an expected duration.
func waitFor(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}
