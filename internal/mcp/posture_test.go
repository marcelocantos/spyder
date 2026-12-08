// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
)

// postureStub is an adapter that folds (🎯T296).
type postureStub struct {
	*stubAdapter
	posture string
	setTo   []string
	setErr  error
}

func (p *postureStub) Posture(_ context.Context, _ string) (device.PostureStatus, error) {
	return device.PostureStatus{Posture: p.posture, Foldable: true, Width: 2208, Height: 1840}, nil
}

func (p *postureStub) SetPosture(_ context.Context, _ string, posture string) (device.PostureStatus, error) {
	p.setTo = append(p.setTo, posture)
	if p.setErr != nil {
		return device.PostureStatus{}, p.setErr
	}
	p.posture, _ = device.NormalizePosture(posture)
	return device.PostureStatus{Posture: p.posture, Foldable: true, Width: 1080, Height: 2092}, nil
}

func TestPostureReadsAndSets(t *testing.T) {
	android := &postureStub{stubAdapter: &stubAdapter{}, posture: device.PostureUnfolded}
	h := newHandlerWithStubs(t, nil, android)

	r := dispatchJSON(t, h, "posture", map[string]any{"device": "Raspberry"})
	if r.IsError {
		t.Fatalf("read: %s", resultText(t, &r))
	}
	var got struct {
		Device  string `json:"device"`
		Posture string `json:"posture"`
		Width   int    `json:"width"`
	}
	if err := json.Unmarshal([]byte(resultText(t, &r)), &got); err != nil || got.Posture != "unfolded" || got.Width != 2208 || got.Device != "Raspberry" {
		t.Fatalf("read: %+v %v", got, err)
	}
	if len(android.setTo) != 0 {
		t.Fatal("a read must not set a posture")
	}

	r = dispatchJSON(t, h, "posture", map[string]any{"device": "Raspberry", "state": "folded"})
	if r.IsError {
		t.Fatalf("set: %s", resultText(t, &r))
	}
	if err := json.Unmarshal([]byte(resultText(t, &r)), &got); err != nil || got.Posture != "folded" || got.Width != 1080 {
		t.Fatalf("set: %+v %v", got, err)
	}
}

func TestPostureRejectsAnUnknownStateBeforeTouchingTheDevice(t *testing.T) {
	android := &postureStub{stubAdapter: &stubAdapter{}}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "posture", map[string]any{"device": "Raspberry", "state": "sideways"})
	if !r.IsError || !strings.Contains(resultText(t, &r), "folded, unfolded, half_open") {
		t.Fatalf("got %s", resultText(t, &r))
	}
	if len(android.setTo) != 0 {
		t.Fatal("SetPosture called for an invalid state")
	}
}

func TestPostureMissingDevice(t *testing.T) {
	h := newTestHandler(t)
	if _, err := h.Dispatch(context.Background(), "posture", map[string]any{"state": "folded"}); err == nil {
		t.Fatal("want an error without device")
	}
}

func TestPostureSurfacesTheAdaptersRefusal(t *testing.T) {
	android := &postureStub{stubAdapter: &stubAdapter{}, setErr: errors.New("posture cannot be forced on a physical device")}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "posture", map[string]any{"device": "Raspberry", "state": "folded"})
	if !r.IsError || !strings.Contains(resultText(t, &r), "cannot be forced") {
		t.Fatalf("got %s", resultText(t, &r))
	}
}

func TestPostureOnAnAdapterThatCannotFold(t *testing.T) {
	h := newHandlerWithStubs(t, &stubAdapter{}, nil)
	r := dispatchJSON(t, h, "posture", map[string]any{"device": "iPad"})
	if !r.IsError || !strings.Contains(resultText(t, &r), "not supported") {
		t.Fatalf("got %s", resultText(t, &r))
	}
}

func TestPostureChangeIsReservationGated(t *testing.T) {
	android := &postureStub{stubAdapter: &stubAdapter{}, posture: device.PostureUnfolded}
	h, resv, _ := newHandlerWithRuns(t, nil, android)
	if _, err := resv.Acquire("Raspberry", "other-owner", 0, "blocking"); err != nil {
		t.Fatal(err)
	}
	r := dispatchJSON(t, h, "posture", map[string]any{"device": "Raspberry", "state": "folded", "owner": "me"})
	if !r.IsError || len(android.setTo) != 0 {
		t.Fatalf("a reserved device was folded: %s", resultText(t, &r))
	}
	// Reading is open to anyone.
	if r := dispatchJSON(t, h, "posture", map[string]any{"device": "Raspberry", "owner": "me"}); r.IsError {
		t.Fatalf("read blocked: %s", resultText(t, &r))
	}
}

func TestScreenshotRefusesADisplayOnASingleDisplayAdapter(t *testing.T) {
	h := newHandlerWithStubs(t, &stubAdapter{}, nil)
	r := dispatchJSON(t, h, "screenshot", map[string]any{"device": "iPad", "display": "3"})
	if !r.IsError || !strings.Contains(resultText(t, &r), "display selection") {
		t.Fatalf("got %s", resultText(t, &r))
	}
}
