// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/selector"
)

// foldTagStub is a stubAdapter that also reports postures: emulator-5556
// is a foldable, every other device is not.
type foldTagStub struct {
	stubAdapter
}

func (p *foldTagStub) Posture(_ context.Context, id string) (device.PostureStatus, error) {
	return device.PostureStatus{Foldable: id == "emulator-5556"}, nil
}

func (p *foldTagStub) SetPosture(_ context.Context, _, _ string) (device.PostureStatus, error) {
	return device.PostureStatus{}, device.ErrPostureUnsupported
}

// A selector asking for a foldable emulator resolves the foldable one,
// even though emulators have no inventory entry to carry the tag.
func TestSelectorResolvesFoldableEmulator(t *testing.T) {
	newTestHandler(t) // hermetic HOME with a test inventory
	android := &foldTagStub{stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{
			{UUID: "emulator-5554", Platform: "android", Model: "sdk_gphone16k_arm64"},
			{UUID: "emulator-5556", Platform: "android", Model: "sdk_gphone16k_arm64"},
		}, nil
	}}}
	h := NewHandlerWithAdapters(&stubAdapter{}, android)

	sel := selector.Selector{Platform: "android", OrientationCapable: true, Tags: []string{"foldable"}}
	info, err := selector.Resolve(sel, h.buildCandidates("android"), nil)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if info.UUID != "emulator-5556" {
		t.Fatalf("resolved %s; want the foldable emulator-5556", info.UUID)
	}

	// Without the tag either emulator may match; with a tag no emulator
	// earns, resolution fails rather than picking a non-foldable.
	sel.Tags = []string{"trifold"}
	if _, err := selector.Resolve(sel, h.buildCandidates("android"), nil); err == nil ||
		!strings.Contains(err.Error(), "tag") {
		t.Fatalf("resolve with an unearned tag: err = %v; want a tag near-miss", err)
	}
}

func TestEmulatorTagsLeavesInputAlone(t *testing.T) {
	newTestHandler(t)
	h := NewHandlerWithAdapters(&stubAdapter{}, &foldTagStub{})
	in := []string{"lab"}
	out := h.emulatorTags(device.Info{UUID: "emulator-5556", Platform: "android"}, in)
	if len(in) != 1 || len(out) != 2 || out[1] != "foldable" {
		t.Fatalf("in %v out %v; want in unchanged and out [lab foldable]", in, out)
	}
	out = h.emulatorTags(device.Info{UUID: "emulator-5554", Platform: "android"}, in)
	if len(out) != 1 {
		t.Fatalf("non-foldable emulator got tags %v", out)
	}
}
