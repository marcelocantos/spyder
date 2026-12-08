// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/paths"
)

// TestFoldCycle_Live is 🎯T296's oracle: on a foldable Android emulator it
// folds and unfolds through the posture verb, captures each display, and
// runs the bundled fold_cycle script, checking each screenshot's size
// against the posture's active display. It runs in-process, so it touches
// only the emulator it is given.
//
// SPYDER_LIVE_FOLD_SERIAL is the emulator's serial (an AVD made from
// pixel_fold, pixel_9_pro_fold or pixel_10_pro_fold). SPYDER_LIVE_FOLD_APK
// deploys that app for the cycle; without it the cycle uses Settings.
func TestFoldCycle_Live(t *testing.T) {
	serial := os.Getenv("SPYDER_LIVE_FOLD_SERIAL")
	if serial == "" {
		t.Skip("set SPYDER_LIVE_FOLD_SERIAL=<foldable emulator serial> to run")
	}
	// Not HOME: adb emu authenticates with ~/.emulator_console_auth_token.
	home := t.TempDir()
	t.Setenv(paths.DataDirEnv, home)
	h := NewHandler()
	ctx := context.Background()

	call := func(verb string, args map[string]any) string {
		t.Helper()
		res, err := h.Dispatch(ctx, verb, args)
		if err != nil {
			t.Fatalf("%s: %v", verb, err)
		}
		if res.IsError {
			t.Fatalf("%s: %s", verb, callText(res))
		}
		return callText(res)
	}
	type status struct {
		Posture  string `json:"posture"`
		Foldable bool   `json:"foldable"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		Displays []struct {
			ID string `json:"id"`
			On bool   `json:"on"`
		} `json:"displays"`
	}
	pngSize := func(path string) (int, int) {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		cfg, err := png.DecodeConfig(f)
		if err != nil {
			t.Fatalf("%s is not a PNG: %v", path, err)
		}
		return cfg.Width, cfg.Height
	}

	var st status
	if err := json.Unmarshal([]byte(call("posture", map[string]any{"device": serial})), &st); err != nil || !st.Foldable {
		t.Fatalf("not a foldable: %+v %v", st, err)
	}
	t.Cleanup(func() { _, _ = h.Dispatch(ctx, "posture", map[string]any{"device": serial, "state": "unfolded"}) })

	sizes := map[string][2]int{}
	for _, want := range []string{"folded", "half_open", "unfolded"} {
		if err := json.Unmarshal([]byte(call("posture", map[string]any{"device": serial, "state": want})), &st); err != nil {
			t.Fatal(err)
		}
		if st.Posture != want || st.Width == 0 {
			t.Fatalf("after %s: %+v", want, st)
		}
		sizes[want] = [2]int{st.Width, st.Height}
		// Each display can be captured by id; the default is the active one.
		for _, d := range st.Displays {
			out := filepath.Join(home, want+"-"+d.ID+".png")
			call("screenshot", map[string]any{"device": serial, "display": d.ID, "path": out})
			pngSize(out)
		}
		out := filepath.Join(home, want+".png")
		call("screenshot", map[string]any{"device": serial, "path": out})
		if w, h := pngSize(out); w != st.Width || h != st.Height {
			t.Errorf("%s: screenshot %dx%d, active display %dx%d", want, w, h, st.Width, st.Height)
		}
	}
	if sizes["folded"] == sizes["unfolded"] {
		t.Fatalf("folding did not change the active display: %v", sizes)
	}

	params := map[string]any{"device": serial, "bundle_id": "com.android.settings"}
	if apk := os.Getenv("SPYDER_LIVE_FOLD_APK"); apk != "" {
		params = map[string]any{"device": serial, "path": apk}
	}
	out := call("run_script", map[string]any{"path": "fold_cycle", "params": params})
	if !strings.Contains(out, `"recipe":"fold_cycle"`) && !strings.Contains(out, `"recipe": "fold_cycle"`) {
		t.Fatalf("fold_cycle emitted no summary: %s", out)
	}
	for _, p := range []string{`"posture":"folded"`, `"posture":"unfolded"`} {
		if !strings.Contains(strings.ReplaceAll(out, `": "`, `":"`), p) {
			t.Errorf("fold_cycle summary lacks %s: %s", p, out)
		}
	}
	t.Logf("fold_cycle: %s", out)
}

// TestDuoDisplays_Live checks the two-screen iPhone Duo simulator (🎯T296):
// screenshot captures the primary screen by default and either screen by
// id, posture lists both screens, and setting a posture fails closed
// because Simulator has no fold control. It only takes screenshots; it
// never powers a screen off (that crashed SpringBoard on 2026-12-08).
//
// SPYDER_LIVE_DUO_UDID is a booted iPhone Duo simulator (iOS 27.2 runtime).
func TestDuoDisplays_Live(t *testing.T) {
	udid := os.Getenv("SPYDER_LIVE_DUO_UDID")
	if udid == "" {
		t.Skip("set SPYDER_LIVE_DUO_UDID=<booted iPhone Duo simulator> to run")
	}
	dir := t.TempDir()
	t.Setenv(paths.DataDirEnv, dir)
	h := NewHandler()
	h.bootedSims = device.BootedSimulators // as SetSimLeases wires it in the daemon
	ctx := context.Background()

	shot := func(display string) map[string]any {
		t.Helper()
		args := map[string]any{"device": udid, "path": filepath.Join(dir, "duo-"+display+".png")}
		if display != "" {
			args["display"] = display
		}
		res, err := h.Dispatch(ctx, "screenshot", args)
		if err != nil || res.IsError {
			t.Fatalf("screenshot display=%q: %v %s", display, err, callText(res))
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(callText(res)), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	def := shot("")
	if def["display"] != "1" || def["width"] != float64(1398) {
		t.Errorf("default screenshot: %v", def)
	}
	if ds, _ := def["displays"].([]any); len(ds) != 2 {
		t.Errorf("default screenshot should list both screens: %v", def["displays"])
	}
	if s := shot("3"); s["width"] != float64(2007) || s["height"] != float64(2853) {
		t.Errorf("display 3: %v", s)
	}
	if s := shot("1"); s["width"] != float64(1398) || s["height"] != float64(2034) {
		t.Errorf("display 1: %v", s)
	}

	res, err := h.Dispatch(ctx, "posture", map[string]any{"device": udid, "state": "folded"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(callText(res), "no fold or posture control") {
		t.Fatalf("posture on the Duo should fail closed: %s", callText(res))
	}
}
