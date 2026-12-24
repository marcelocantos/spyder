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
		if strings.Contains(text, localauth.Path()) || strings.Contains(text, os.Getenv("HOME")) {
			t.Errorf("%s: the refusal names the credential file's absolute path: %s", tc.name, text)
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

// Only the dashboard's reads are open, and those only without an
// argument that names a host file or carries a URL or environment.
func TestOwnerGate_OpensOnlyTheDashboardReads(t *testing.T) {
	gateOn(t)
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"devices", nil},
		{"devices", map[string]any{"platform": "all"}},
		{"battery_history", map[string]any{"device": "d"}},
		{"app_channel_list", nil},
		{"app_state", map[string]any{"session_id": "s"}},
		{"app_state_slices", map[string]any{"session_id": "s"}},
		{"app_tweak_list", map[string]any{"session_id": "s"}},
		{"app_screenshot", map[string]any{"session_id": "s", "inline": true}},
		{"app_screenshot", map[string]any{"session_id": "s", "inline": true, "path": ""}},
	} {
		if why := ownerOnly(tc.name, tc.args); why != "" {
			t.Errorf("%s %v needs the credential (%s); the dashboard calls it without", tc.name, tc.args, why)
		}
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"app_screenshot", map[string]any{"path": "/tmp/x.png"}},
		// Without inline the screenshot is saved to a file on this Mac.
		{"app_screenshot", map[string]any{"session_id": "s"}},
		{"app_screenshot", map[string]any{"session_id": "s", "inline": false}},
		// Draining the app's log takes the lines from the next reader.
		{"app_log_get", map[string]any{"session_id": "s"}},
		// A live battery tick probes devices and writes the database.
		{"battery_history", map[string]any{"sample": true}},
		// A query program runs inside spyder.
		{"app_state", map[string]any{"session_id": "s", "slice": "x", "select": "[range(100000000)]"}},
		{StreamStatsRoute, nil},
		{StreamSessionsRoute, nil},
		{VerifyFeedRoute, nil},
		{"devices", map[string]any{"webhook_url": "https://example.invalid/"}},
		{"app_state", map[string]any{"t3_thread": "abc"}},
		{"app_state", map[string]any{"env": map[string]any{"DYLD_INSERT_LIBRARIES": "/x"}}},
		{"not_a_verb", nil},
		// Destructive verbs, device control and the verify evidence the
		// review named.
		{"uninstall_app", map[string]any{"device": "d", "bundle_id": "com.x"}},
		{"sim_delete", map[string]any{"udid": "u"}},
		{"sim_prune_runtimes", nil},
		{"emu_delete", map[string]any{"name": "n"}},
		{"input_tap", map[string]any{"device": "d"}},
		{"input_swipe", map[string]any{"device": "d"}},
		{"input_key", map[string]any{"device": "d"}},
		{"input_text", map[string]any{"device": "d"}},
		{"ui_tap", map[string]any{"device": "d"}},
		{"system_alert_tap", map[string]any{"device": "d"}},
		{"device_setting", map[string]any{"device": "d"}},
		{"verify_detail", map[string]any{"run_id": "r"}},
		{"verify_report", map[string]any{"run_id": "r"}},
		{"verify_answer", map[string]any{"run_id": "r", "gate_id": "g", "choice_id": "c"}},
		{"verify_now", map[string]any{"run_id": "r", "step_id": "s"}},
		{"reserve", map[string]any{"device": "d", "script_path": "/x/y.star"}},
		{"launch_app", map[string]any{"device": "d", "bundle_id": "com.x"}},
		{"app_exec", map[string]any{"script": "emit(1)"}},
		{"telemetry_query", map[string]any{"sql": "select 1"}},
		{LogStreamVerb, nil},
		{VerifyReportRoute, nil},
	} {
		if why := ownerOnly(tc.name, tc.args); why == "" {
			t.Errorf("%s %v is open to a caller without the credential", tc.name, tc.args)
		}
	}
}

// A script reaches exactly the verbs its caller could call. app_exec is
// itself an owner verb, so this goes beneath it: the verb table a script
// gets under a context without the credential refuses verify, and the
// same table under the owner's context runs it.
func TestOwnerGate_ScriptsInheritTheirCaller(t *testing.T) {
	gateOn(t)
	h := NewHandler()
	args := map[string]any{"workflow": gateWorkflow, "validate_only": true}

	res, err := h.scriptVerbs(context.Background())["verify"](args)
	if err != nil || res == nil || !res.IsError || !strings.Contains(toolResultText(res), "owner_credential_required") {
		t.Fatalf("script verb without the credential: %v %+v", err, res)
	}
	res, err = h.scriptVerbs(localauth.WithTrusted(context.Background()))["verify"](args)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("script verb with the credential: %v %s", err, toolResultText(res))
	}
	// And app_exec, the one MCP tool, needs the credential itself.
	text, isErr := gateText(t, h, context.Background(), "app_exec", map[string]any{"script": "emit(1)"})
	if !isErr || !strings.Contains(text, "owner_credential_required") {
		t.Fatalf("app_exec without the credential: isError=%v %s", isErr, text)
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
// host program, a URL, an environment, a query or a thread to write to.
var hostArgName = regexp.MustCompile(`(^|_)(path|out|output|file|dir|cwd|glob|install|workflow|command|argv|script|url|uri|env|sql|query|t3_thread|webhook)$`)

// Default-deny: every verb and gated route is in verbRules, every name in
// verbRules is a verb or a gated route, and an open verb has no argument
// that looks like a host path, URL, environment or query unless the gate
// covers it. A new verb fails here until someone classifies it.
func TestOwnerGateClassifiesEveryVerb(t *testing.T) {
	h := NewHandler()
	verbs := map[string]bool{LogStreamVerb: true, VerifyReportRoute: true, VerifyFeedRoute: true, StreamStatsRoute: true, StreamSessionsRoute: true, PasskeyRegisterRoute: true, PasskeyKeysRoute: true, DashboardTicketRoute: true}
	for name := range h.toolHandlers() {
		verbs[name] = true
	}
	for name := range h.contextHandlers() {
		verbs[name] = true
	}
	schemas := map[string][]string{}
	for _, d := range legacyDefinitions() {
		verbs[d.Name] = true
		for arg := range d.InputSchema.Properties {
			schemas[d.Name] = append(schemas[d.Name], arg)
		}
	}
	for name := range verbs {
		if _, ok := verbRules[name]; !ok {
			t.Errorf("%s is not in verbRules: classify it as openVerb (with why a caller without the credential needs it) or ownerVerb", name)
		}
	}
	for name, rule := range verbRules {
		if !verbs[name] {
			t.Errorf("verbRules names %q, which is not a verb", name)
		}
		if strings.TrimSpace(rule.why) == "" {
			t.Errorf("verbRules[%q] gives no reason", name)
		}
		if !rule.open {
			continue
		}
		for _, arg := range schemas[name] {
			if !hostArgName.MatchString(arg) {
				continue
			}
			if _, ok := openVerbArgs[name][arg]; ok {
				continue
			}
			if _, ok := ownerArgsAnyVerb[arg]; ok {
				continue
			}
			t.Errorf("open verb %s takes %s, which looks like a host path, URL, environment or query: gate it in openVerbArgs, or make %s an owner verb", name, arg, name)
		}
	}
	for name := range openVerbArgs {
		if r, ok := verbRules[name]; !ok || !r.open {
			t.Errorf("openVerbArgs names %q, which is not an open verb", name)
		}
	}
	// The open list is exactly this, and so is what each open verb takes
	// without the credential. A new open verb, or a new argument on one,
	// fails here until someone decides it is safe for any process that
	// can reach the port: a read with no side effect that drains, writes,
	// probes, runs a program or names a host resource.
	wantOpen := map[string][]string{
		"devices":          {"platform"},
		"battery_history":  {"since", "until", "device", "bucket_s", "listener_id", "device_id", "bundle_id"},
		"app_channel_list": {},
		"app_state_slices": {"session_id", "device", "bundle_id"},
		"app_state":        {"session_id", "device", "bundle_id", "slice"},
		"app_tweak_list":   {"session_id", "device", "bundle_id"},
		"app_screenshot":   {"session_id", "device", "bundle_id", "inline"},
	}
	for name, rule := range verbRules {
		if !rule.open {
			continue
		}
		allowed, listed := wantOpen[name]
		if !listed {
			t.Errorf("%s is open but the test's open list does not name it: review before growing it", name)
			continue
		}
		ok := map[string]bool{}
		for _, a := range allowed {
			ok[a] = true
		}
		for _, arg := range schemas[name] {
			if _, gated := openVerbArgs[name][arg]; gated {
				continue
			}
			if _, gated := ownerArgsAnyVerb[arg]; gated {
				continue
			}
			if !ok[arg] {
				t.Errorf("open verb %s takes %s, which no one has cleared for a caller without the credential: gate it in openVerbArgs or clear it in this list", name, arg)
			}
		}
	}
	for name := range wantOpen {
		if r := verbRules[name]; !r.open {
			t.Errorf("the test's open list names %s, which is not open", name)
		}
	}
}

// The health surface (and so `spyder status` and `spyder doctor`) shows
// whether the gate is off.
func TestOwnerGate_HealthShowsTheSwitch(t *testing.T) {
	t.Setenv(OwnerGateEnv, "off")
	if got := NewHandler().HealthReport().OwnerGate; got != "off" {
		t.Fatalf("owner_gate with the switch off = %q", got)
	}
	gateOn(t)
	if got := NewHandler().HealthReport().OwnerGate; got != "on" {
		t.Fatalf("owner_gate with the switch on = %q", got)
	}
}
