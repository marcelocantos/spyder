// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/pending"
)

func TestPendingAction_RunsOnItsDeviceUnderReservation(t *testing.T) {
	var launchedOn, heldBy string
	var h *Handler
	stub := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		launchedOn = id + "/" + bundle
		if r, ok := h.reservations.Get("Raspberry"); ok {
			heldBy = r.Owner
		}
		return nil
	}}
	h, store := newHandlerWithReservations(t, nil, stub)
	h.SetLaunchRegistryPath(t.TempDir() + "/launched.json")
	a := pending.Action{ID: "pa-1", Device: "Raspberry", DeviceID: "R5CR112X76K", Platform: "android",
		Script: pendingShorthand, Params: map[string]string{"launch": "com.example.app"}}
	out, err := h.RunPendingAction(context.Background(), a)
	if err != nil {
		t.Fatalf("RunPendingAction: %v (output %q)", err, out)
	}
	if launchedOn != "R5CR112X76K/com.example.app" {
		t.Fatalf("launched %q, want the action's device and bundle", launchedOn)
	}
	if heldBy != "pending:pa-1" {
		t.Fatalf("reservation during the run held by %q, want pending:pa-1", heldBy)
	}
	if _, ok := store.Get("Raspberry"); ok {
		t.Fatal("reservation still held after the run")
	}
	if got := h.launched.OnDevice("R5CR112X76K"); len(got) != 0 {
		t.Fatalf("idle policy still owns %v; the launched app should be handed over", got)
	}
}

// Round 2 of the review: unattended work runs no scripts. An action
// with a script of its own is refused when it is made and, if an older
// daemon stored one, when it comes to run; nothing reaches a device.
func TestPendingAction_ScriptsAreNotRunUnattended(t *testing.T) {
	launched := false
	stub := &stubAdapter{launchApp: func(string, string, map[string]string) error { launched = true; return nil }}
	h, _ := newHandlerWithReservations(t, stub, stub)
	a := pending.Action{ID: "pa-2", Device: "Raspberry", DeviceID: "R5CR112X76K", Platform: "android"}
	for _, script := range []string{
		`launch_app(bundle_id = "x")`,
		`ensure_session(bundle_id = "x")`,
		`deploy_app(path = "/x.apk")`,
		`input_tap(x = 1, y = 1)`,
		pendingShorthand + `input_text(text = "x")`,
	} {
		a.Script = script
		_, err := h.RunPendingAction(context.Background(), a)
		if err == nil || !strings.Contains(err.Error(), "no longer runs scripts unattended") {
			t.Errorf("%s: err %v, want a refusal to run scripts unattended", script, err)
		}
	}
	if launched {
		t.Fatal("a script reached a device")
	}
	m, err := pending.Open(&pending.Args{Path: t.TempDir() + "/pending.json"})
	if err != nil {
		t.Fatal(err)
	}
	h.SetPending(m)
	for _, args := range []map[string]any{
		{"device": "Raspberry", "script": "emit(1)", "t3_thread": "t"},
		{"device": "Raspberry", "script_path": "bundled:fold_cycle", "t3_thread": "t"},
	} {
		r := dispatchJSON(t, h, "pending_add", args)
		if !r.IsError || !strings.Contains(resultText(t, &r), "no longer runs scripts unattended") {
			t.Errorf("pending_add %v: %s", args, resultText(t, &r))
		}
	}
	if n := len(m.List()); n != 0 {
		t.Fatalf("%d scripted action(s) registered", n)
	}
}

func TestPendingAction_FailureCarriesTheToolError(t *testing.T) {
	stub := &stubAdapter{launchApp: func(string, string, map[string]string) error { return errFake("INSTALL_FAILED_VERSION_DOWNGRADE") }}
	h, _ := newHandlerWithReservations(t, nil, stub)
	a := pending.Action{ID: "pa-3", Device: "Raspberry", DeviceID: "R5CR112X76K", Platform: "android",
		Script: pendingShorthand, Params: map[string]string{"launch": "com.example.app"}}
	_, err := h.RunPendingAction(context.Background(), a)
	if err == nil || !strings.Contains(err.Error(), "INSTALL_FAILED_VERSION_DOWNGRADE") {
		t.Fatalf("err %v, want the tool's own error", err)
	}
}

type errFake string

func (e errFake) Error() string { return string(e) }

func TestPendingAction_ReportsToThreadAndWebhook(t *testing.T) {
	var gotThread, gotMsg string
	old := t3ThreadSend
	t3ThreadSend = func(thread, msg string) error { gotThread, gotMsg = thread, msg; return nil }
	t.Cleanup(func() { t3ThreadSend = old })
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}))
	defer srv.Close()

	h := newTestHandler(t)
	a := pending.Action{ID: "pa-4", Device: "Fold", Script: "emit(1)", State: pending.StateDone, Note: "install Orthograph", T3Thread: "thread-x", Output: "installed"}
	if err := h.ReportPendingAction(context.Background(), pending.Report{Action: a, WebhookURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	if gotThread != "thread-x" || !strings.Contains(gotMsg, "install Orthograph on Fold is done") || !strings.Contains(gotMsg, "installed") {
		t.Fatalf("thread %q message %q", gotThread, gotMsg)
	}
	if body["event"] != "pending.done" || body["event_id"] != "pa-4:done" {
		t.Fatalf("webhook body %v", body)
	}
}

func TestPendingAdd_ValidatesAndUsesInventory(t *testing.T) {
	h := newTestHandler(t)
	m, err := pending.Open(&pending.Args{Path: t.TempDir() + "/pending.json"})
	if err != nil {
		t.Fatal(err)
	}
	h.SetPending(m)
	r := dispatchJSON(t, h, "pending_add", map[string]any{"device": "Raspberry", "launch": "com.example.app", "t3_thread": "thread-x"})
	if r.IsError {
		t.Fatalf("pending_add: %s", resultText(t, &r))
	}
	var a pending.Action
	if err := json.Unmarshal([]byte(resultText(t, &r)), &a); err != nil {
		t.Fatal(err)
	}
	if a.DeviceID != "R5CR112X76K" || a.Platform != "android" || a.State != pending.StateWaiting {
		t.Fatalf("action %+v", a)
	}
	for want, args := range map[string]map[string]any{
		"unknown device":           {"device": "Nope", "launch": "x", "t3_thread": "t"},
		"t3_thread or webhook_url": {"device": "Raspberry", "launch": "x"},
		"must be absolute":         {"device": "Raspberry", "install": "app.apk", "t3_thread": "t"},
		"install path":             {"device": "Raspberry", "install": "/no/such/app.apk", "t3_thread": "t"},
	} {
		r := dispatchJSON(t, h, "pending_add", args)
		if !r.IsError || !strings.Contains(resultText(t, &r), want) {
			t.Errorf("%v: %s, want error containing %q", args, resultText(t, &r), want)
		}
	}
}

// An action with no script reports the transition itself (🎯T314).
func TestPendingAction_NotifyOnlyReportsTheTransition(t *testing.T) {
	h, _ := newHandlerWithReservations(t, nil, &stubAdapter{})
	a := pending.Action{ID: "pa-5", Device: "A9 tablet", DeviceID: "R8YY104M39Z", Platform: "android", When: pending.WhenUsable, Note: "the regression can resume"}
	out, err := h.RunPendingAction(context.Background(), a)
	if err != nil || !strings.Contains(out, "A9 tablet is usable") {
		t.Fatalf("out %q err %v", out, err)
	}
	if got, held := h.reservations.Get("A9 tablet"); held {
		t.Fatalf("notify-only action took a lease: %+v", got)
	}
	a.State, a.Output = pending.StateDone, out
	msg := pendingMessage(a)
	if msg != "spyder: A9 tablet is usable (connected, authorised, booted and unlocked) now (pa-5): the regression can resume." {
		t.Fatalf("message %q", msg)
	}
}
