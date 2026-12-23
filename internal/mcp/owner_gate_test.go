// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/localauth"
)

// gateOn turns the owner gate on for one test (TestMain turns it off).
func gateOn(t *testing.T) {
	t.Helper()
	t.Setenv(OwnerGateEnv, "")
}

func gateText(t *testing.T, h *Handler, ctx context.Context, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := h.Dispatch(ctx, name, args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcpgo.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

const gateWorkflow = "name: gate\nsteps:\n  - id: a\n    type: shell\n    argv: [\"/usr/bin/true\"]\n"

// A caller with no credential is refused every owner verb, and the
// refusal says how to get through. The same call with the credential
// reaches the verb.
func TestOwnerGate_RefusesWithoutTheCredential(t *testing.T) {
	gateOn(t)
	h := NewHandler()
	marker := filepath.Join(t.TempDir(), "ran")
	shell := "name: gate\nsteps:\n  - id: a\n    type: shell\n    command: \"touch " + marker + "\"\n"
	secret := filepath.Join(t.TempDir(), "secret.star")
	if err := os.WriteFile(secret, []byte("hunter2 is not starlark"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "shot.png")

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"verify", map[string]any{"workflow": shell}},
		{"verify", map[string]any{"workflow": gateWorkflow, "validate_only": true}},
		{"verify", map[string]any{"workflow_path": secret}},
		{"app_exec", map[string]any{"script_path": secret}},
		{"run_script", map[string]any{"path": secret}},
		{"run_script", map[string]any{"name": "./x.star"}},
		{"screenshot", map[string]any{"device": "d", "path": out}},
		{"app_screenshot", map[string]any{"path": out}},
		{"pull_parity_frame", map[string]any{"device": "d", "seq": float64(1), "out": out}},
		{"baseline_update", map[string]any{"screenshot_path": secret}},
		{"diff", map[string]any{"screenshot_path": secret}},
		{"install_app", map[string]any{"device": "d", "path": "/tmp/x.apk"}},
		{"deploy_app", map[string]any{"device": "d", "path": "/tmp/x.apk"}},
		{"ensure_session", map[string]any{"device": "d", "path": "/tmp/x.apk"}},
		{"launch_player", map[string]any{"device": "d", "path": "/tmp/x.apk"}},
		{"order_add", map[string]any{"bundle_id": "com.x", "glob": "/tmp/*.apk"}},
		{"order_remove", map[string]any{"id": "o1"}},
		{"pending_add", map[string]any{"device": "d", "install": "/tmp/x.apk"}},
		{"notify_when_connected", map[string]any{"device": "d", "t3_thread": "abc"}},
	} {
		text, isErr := gateText(t, h, context.Background(), tc.name, tc.args)
		if !isErr || !strings.Contains(text, "owner_credential_required") {
			t.Errorf("%s %v: want an owner_credential_required refusal, got isError=%v %q", tc.name, tc.args, isErr, text)
			continue
		}
		for _, want := range []string{localauth.Header, "spyder local-auth"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: the refusal does not mention %q: %s", tc.name, want, text)
			}
		}
		if strings.Contains(text, "hunter2") {
			t.Errorf("%s: the refusal shows the file's contents: %s", tc.name, text)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a shell step ran for a caller without the credential")
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("a file was written for a caller without the credential")
	}

	// With the credential the verb itself answers.
	trusted := localauth.WithTrusted(context.Background())
	text, isErr := gateText(t, h, trusted, "verify", map[string]any{"workflow": gateWorkflow, "validate_only": true})
	if isErr || strings.Contains(text, "owner_credential_required") {
		t.Fatalf("verify with the credential: isError=%v %s", isErr, text)
	}
	text, _ = gateText(t, h, trusted, "install_app", map[string]any{"device": "d", "path": "/nonexistent/x.apk"})
	if strings.Contains(text, "owner_credential_required") {
		t.Fatalf("install_app with the credential was refused by the gate: %s", text)
	}
}

// What needs no credential stays open: the verbs agents and the dashboard
// use all day.
func TestOwnerGate_LeavesOrdinaryVerbsOpen(t *testing.T) {
	gateOn(t)
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"devices", nil},
		{"screenshot", map[string]any{"device": "d"}},
		{"screenshot", map[string]any{"device": "d", "path": ""}},
		{"app_screenshot", map[string]any{"inline": true}},
		{"app_exec", map[string]any{"script": "emit(1)"}},
		{"app_exec", map[string]any{"script_path": "skeleton"}},
		{"app_exec", map[string]any{"script_path": "bundled:skeleton"}},
		{"run_script", map[string]any{"name": "skeleton"}},
		{"reserve", map[string]any{"device": "d", "script_path": "/x/y.star"}},
		{"verify_status", nil},
		{"verify_answer", map[string]any{"run_id": "r", "gate_id": "g", "choice_id": "c"}},
		{"verify_now", map[string]any{"run_id": "r", "step_id": "s"}},
		{"launch_player", map[string]any{"device": "d"}},
		{"ensure_session", map[string]any{"device": "d", "bundle_id": "com.x"}},
		{"orders", nil},
		{"pending", nil},
		{"terminate_app", map[string]any{"device": "d", "bundle_id": "com.x"}},
	} {
		if why := ownerOnly(tc.name, tc.args); why != "" {
			t.Errorf("%s %v needs the credential (%s); it should not", tc.name, tc.args, why)
		}
	}
}

// A script reaches exactly the verbs its caller could call: an inline
// script from a caller without the credential cannot run verify, and the
// same script from the owner can.
func TestOwnerGate_ScriptsInheritTheirCaller(t *testing.T) {
	gateOn(t)
	h := NewHandler()
	script := "r = verify(workflow=" + starQuote(gateWorkflow) + ", validate_only=True)\nemit(r)\n"

	text, isErr := gateText(t, h, context.Background(), "app_exec", map[string]any{"script": script})
	if !isErr || !strings.Contains(text, "owner_credential_required") {
		t.Fatalf("script without the credential: isError=%v %s", isErr, text)
	}
	text, isErr = gateText(t, h, localauth.WithTrusted(context.Background()), "app_exec", map[string]any{"script": script})
	if isErr {
		t.Fatalf("script with the credential: %s", text)
	}
}

func starQuote(s string) string {
	return "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n").Replace(s) + "\""
}

// The switch for recovering a machine whose clients cannot send the
// credential.
func TestOwnerGate_OffSwitch(t *testing.T) {
	t.Setenv(OwnerGateEnv, "off")
	if res := ownerGate(context.Background(), "verify", nil); res != nil {
		t.Fatal("gate refused although it is off")
	}
	t.Setenv(OwnerGateEnv, "")
	if res := ownerGate(context.Background(), "verify", nil); res == nil {
		t.Fatal("gate let verify through without the credential")
	}
}

// hostArgName matches argument names that usually carry a host path, a
// host program or a thread to write to.
var hostArgName = regexp.MustCompile(`(^|_)(path|out|output|file|dir|cwd|glob|install|workflow|command|argv|t3_thread)$`)

// Every verb argument that looks like a host path is either covered by
// the gate or listed in hostArgsExempt with a reason. A new one fails
// here until someone decides which.
func TestOwnerGateCoversHostArguments(t *testing.T) {
	for _, d := range legacyDefinitions() {
		for arg := range d.InputSchema.Properties {
			if !hostArgName.MatchString(arg) {
				continue
			}
			if _, ok := ownerVerbs[d.Name]; ok {
				continue
			}
			if _, ok := ownerArgs[d.Name][arg]; ok {
				continue
			}
			if _, ok := ownerArgsAnyVerb[arg]; ok {
				continue
			}
			covered := false
			for _, a := range scriptRefArgs[d.Name] {
				covered = covered || a == arg
			}
			if covered {
				continue
			}
			if _, ok := hostArgsExempt[d.Name+"."+arg]; ok {
				continue
			}
			t.Errorf("%s.%s looks like a host path or program and the owner gate does not cover it: add it to ownerArgs (or ownerVerbs), or to hostArgsExempt with the reason it is safe", d.Name, arg)
		}
	}
	// Every name in the tables is a real verb.
	known := map[string]bool{}
	h := NewHandler()
	for name := range h.toolHandlers() {
		known[name] = true
	}
	for name := range h.contextHandlers() {
		known[name] = true
	}
	known["app_exec"], known["launch_app"] = true, true
	for name := range ownerVerbs {
		if !known[name] {
			t.Errorf("ownerVerbs names %q, which is not a verb", name)
		}
	}
	for name := range ownerArgs {
		if !known[name] {
			t.Errorf("ownerArgs names %q, which is not a verb", name)
		}
	}
}
