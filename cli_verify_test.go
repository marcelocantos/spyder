// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/marcelocantos/spyder/internal/daemon"
	"github.com/marcelocantos/spyder/internal/testhome"
)

func TestCLI_VerifyTwicePrintsStatusAndSkips(t *testing.T) {
	bin := buildSpyder(t)
	testhome.Set(t, t.TempDir())

	var background sync.WaitGroup
	t.Cleanup(background.Wait)
	handler, _, _, logCap, appChan := daemon.Build(daemon.Config{Version: "test", Background: &background})
	t.Cleanup(func() {
		if appChan != nil {
			appChan.Close()
		}
		if logCap != nil {
			logCap.Close()
		}
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	cwd := t.TempDir()
	marker := filepath.Join(cwd, "prep.log")
	wf := filepath.Join(cwd, "sample.yaml")
	body := `
name: cli-sample
params:
  device: handset
steps:
  - id: hello
    type: shell
    argv: ["/bin/sh", "-c", "echo prep >> ` + marker + `"]
  - id: ask
    type: human_gate
    prompt: Look
    choices:
      - id: pass
        label: Yes
      - id: fail
        label: No
        outcome: investigate
`
	if err := os.WriteFile(wf, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(answer string) (string, int) {
		cmd := exec.Command(bin, "verify", wf, "--cwd", cwd, "--answer", "ask="+answer)
		cmd.Env = append(os.Environ(), "SPYDER_DAEMON_URL="+ts.URL)
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("verify: %v\n%s", err, out)
			}
		}
		return string(out), code
	}

	out1, code1 := run("pass")
	if code1 != 0 {
		t.Fatalf("first run exit %d\n%s", code1, out1)
	}
	for _, want := range []string{
		"======== STATUS passed ========",
		"workflow: cli-sample",
		"device: handset",
		"hello  ok",
		"ask  ok",
		"choice=pass",
		"======== END STATUS ========",
	} {
		if !strings.Contains(out1, want) {
			t.Errorf("first STATUS missing %q\n%s", want, out1)
		}
	}

	out2, code2 := run("pass")
	if code2 != 0 {
		t.Fatalf("second run exit %d\n%s", code2, out2)
	}
	if !strings.Contains(out2, "======== STATUS passed ========") {
		t.Fatalf("second STATUS:\n%s", out2)
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), "prep") != 1 {
		t.Fatalf("prep ran %d times; second run should skip passed steps\nfirst:\n%s\nsecond:\n%s",
			strings.Count(string(b), "prep"), out1, out2)
	}

	if err := os.Remove(filepath.Join(cwd, "verify-runs", "resume", "cli-sample.json")); err != nil {
		t.Fatal(err)
	}
	out3, code3 := run("fail")
	if code3 != 2 || !strings.Contains(out3, "STATUS investigate") || !strings.Contains(out3, "choice=fail") {
		t.Fatalf("investigate exit %d\n%s", code3, out3)
	}
	var reportDir string
	for _, line := range strings.Split(out3, "\n") {
		if strings.HasPrefix(line, "report: ") {
			reportDir = strings.TrimPrefix(line, "report: ")
		}
	}
	if reportDir == "" {
		t.Fatalf("missing report path\n%s", out3)
	}
	data, err := os.ReadFile(filepath.Join(reportDir, "report.json"))
	if err != nil {
		t.Fatalf("investigate report: %v\n%s", err, out3)
	}
	var report struct {
		Status       string `json:"status"`
		ExitCode     int    `json:"exit_code"`
		FailedStepID string `json:"failed_step_id"`
		FailedReason string `json:"failed_reason"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "investigate" || report.ExitCode != 2 || report.FailedStepID != "ask" || report.FailedReason != "human_gate: choice=fail" {
		t.Fatalf("investigate report = %+v", report)
	}
}

func TestCLI_VerifyUnattendedThenReviewDeferred(t *testing.T) {
	bin := buildSpyder(t)
	testhome.Set(t, t.TempDir())
	var background sync.WaitGroup
	t.Cleanup(background.Wait)
	handler, _, _, logCap, appChan := daemon.Build(daemon.Config{Version: "test", Background: &background})
	t.Cleanup(func() {
		if appChan != nil {
			appChan.Close()
		}
		if logCap != nil {
			logCap.Close()
		}
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	cwd := t.TempDir()
	marker := filepath.Join(cwd, "steps.log")
	wf := filepath.Join(cwd, "unattended.yaml")
	body := `
name: cli-unattended
steps:
  - id: build
    type: shell
    always_run: true
    argv: [/bin/sh, -c, "echo build >> ` + marker + `"]
  - id: owner
    type: human_gate
    requires: [build]
    prompt: Is it right?
    choices:
      - id: pass
        label: Yes
  - id: after
    type: shell
    requires: [owner]
    review_replay: true
    argv: [/bin/sh, -c, "echo after >> ` + marker + `"]
cleanup:
  - id: stop
    type: shell
    argv: [/bin/sh, -c, "echo cleanup >> ` + marker + `"]
`
	if err := os.WriteFile(wf, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(flags ...string) (string, int) {
		args := append([]string{"verify", wf, "--cwd", cwd}, flags...)
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "SPYDER_DAEMON_URL="+ts.URL)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), ee.ExitCode()
		}
		t.Fatalf("verify: %v\n%s", err, out)
		return "", 0
	}
	prepared, code := run("--defer-human-gates")
	if code != 4 || !strings.Contains(prepared, "STATUS prepared") || !strings.Contains(prepared, "owner  deferred") || strings.Contains(prepared, "choice=pass") {
		t.Fatalf("unattended exit %d\n%s", code, prepared)
	}
	reviewed, code := run("--review-deferred", "--answer", "owner=pass")
	if code != 0 || !strings.Contains(reviewed, "STATUS passed") || !strings.Contains(reviewed, "owner  ok") {
		t.Fatalf("review exit %d\n%s", code, reviewed)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	for label, want := range map[string]int{"build": 1, "after": 2, "cleanup": 2} {
		if got := strings.Count(string(data), label); got != want {
			t.Errorf("%s ran %d times; want %d\n%s", label, got, want, data)
		}
	}
}

// Keep the Go caches used by the parent build when TestMain isolates HOME.
var buildEnv = os.Environ()

// sharedSpyder is the CLI binary the tests in this package drive. It is
// built once per test process: each `go build` links the whole daemon, and
// three of them in a row took over ten minutes on a machine under heavy
// load (cv job 423), which killed the package at go test's default
// timeout. TestMain removes the directory when the run ends.
var sharedSpyder struct {
	once sync.Once
	dir  string
	bin  string
	err  error
	out  []byte
}

func buildSpyder(t *testing.T) string {
	t.Helper()
	sharedSpyder.once.Do(func() {
		dir, err := os.MkdirTemp("", "spyder-cli-test-")
		if err != nil {
			sharedSpyder.err = err
			return
		}
		sharedSpyder.dir = dir
		sharedSpyder.bin = filepath.Join(dir, "spyder")
		cmd := exec.Command("go", "build", "-o", sharedSpyder.bin, ".")
		cmd.Env = buildEnv
		cmd.Dir = "."
		sharedSpyder.out, sharedSpyder.err = cmd.CombinedOutput()
	})
	if sharedSpyder.err != nil {
		t.Fatalf("go build: %v\n%s", sharedSpyder.err, sharedSpyder.out)
	}
	return sharedSpyder.bin
}

// removeSharedSpyder deletes the binary built by buildSpyder, if any.
func removeSharedSpyder() {
	if sharedSpyder.dir != "" {
		_ = os.RemoveAll(sharedSpyder.dir)
	}
}
