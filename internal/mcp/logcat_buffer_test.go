// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/logcatbuf"
)

// fakeLogcatDevices answers boot-id reads and logcat -g / -G for several
// devices, each starting with a 256 KiB buffer.
type fakeLogcatDevices struct {
	mu    sync.Mutex
	boot  map[string]string
	size  map[string]int64
	grows map[string]int
}

func (f *fakeLogcatDevices) adb(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	serial, cmd := args[1], strings.Join(args[2:], " ")
	switch {
	case strings.Contains(cmd, "boot_id"):
		return []byte(f.boot[serial] + "\n"), nil
	case cmd == "logcat -b main -g":
		return []byte("main: ring buffer is " + logcatbuf.SizeArg(f.size[serial]) + "iB (1 MiB consumed)\n"), nil
	case strings.HasPrefix(cmd, "logcat -G "):
		n, _ := logcatbuf.ParseSize(strings.TrimPrefix(cmd, "logcat -G "))
		f.size[serial] = n
		f.grows[serial]++
		return nil, nil
	case strings.HasPrefix(cmd, "shell setprop"):
		return nil, errors.New("Failed to set property")
	}
	return nil, errors.New("unexpected adb " + cmd)
}

// TestLogcatBuffers_AttachRebootAndOptOut: a device is sized on first
// sight and shows logcat_buffer on device_state and devices rows; the same
// boot is left alone; a new boot id (a reboot) re-applies; an inventory
// size override is honoured and "off" opts a device out.
func TestLogcatBuffers_AttachRebootAndOptOut(t *testing.T) {
	h := newTestHandler(t)
	inv := `[
  {"alias": "Raspberry", "platform": "android", "android_serial": "R5CR112X76K"},
  {"alias": "Big", "platform": "android", "android_serial": "BIG1", "attrs": {"logcat_buffer": "32M"}},
  {"alias": "Mine", "platform": "android", "android_serial": "MINE1", "attrs": {"logcat_buffer": "off"}}
]`
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json"), []byte(inv), 0o600); err != nil {
		t.Fatal(err)
	}
	h.android = &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{
			{UUID: "R5CR112X76K", Platform: "android", Model: "SM-G9980"},
			{UUID: "BIG1", Platform: "android", Model: "Pixel"},
			{UUID: "MINE1", Platform: "android", Model: "Pixel Fold"},
			{UUID: "emulator-5554", Platform: "android", Model: "sdk"},
		}, nil
	}}
	f := &fakeLogcatDevices{
		boot:  map[string]string{"R5CR112X76K": "b1", "BIG1": "b1", "MINE1": "b1", "emulator-5554": "b1"},
		size:  map[string]int64{"R5CR112X76K": 256 << 10, "BIG1": 256 << 10, "MINE1": 256 << 10, "emulator-5554": 256 << 10},
		grows: map[string]int{},
	}
	pass := h.SetLogcatBufferAdbForTest(f.adb)

	pass(context.Background())
	if f.grows["R5CR112X76K"] != 1 || f.size["R5CR112X76K"] != logcatbuf.DefaultBytes {
		t.Fatalf("first sight: grows %v sizes %v", f.grows, f.size)
	}
	if f.size["BIG1"] != 32<<20 {
		t.Errorf("inventory size override ignored: %d", f.size["BIG1"])
	}
	if f.grows["MINE1"] != 0 || f.grows["emulator-5554"] != 0 {
		t.Errorf("opted-out device or emulator was touched: %v", f.grows)
	}

	res, err := h.handleDeviceState(map[string]any{"device": "Raspberry"})
	if err != nil || res.IsError {
		t.Fatalf("device_state: %v %s", err, statsText(res))
	}
	var st struct {
		Logcat *logcatbuf.Status `json:"logcat_buffer"`
	}
	if err := json.Unmarshal([]byte(statsText(res)), &st); err != nil || st.Logcat == nil ||
		st.Logcat.SizeBytes != logcatbuf.DefaultBytes || !st.Logcat.Changed || st.Logcat.BootID != "b1" {
		t.Fatalf("device_state logcat_buffer: %s", statsText(res))
	}

	// Same boot: left alone.
	pass(context.Background())
	if f.grows["R5CR112X76K"] != 1 {
		t.Fatalf("re-applied on the same boot: %v", f.grows)
	}

	// Reboot: the buffer is back at the default and a new boot id shows.
	f.mu.Lock()
	f.boot["R5CR112X76K"], f.size["R5CR112X76K"] = "b2", 256<<10
	f.mu.Unlock()
	pass(context.Background())
	if f.grows["R5CR112X76K"] != 2 || f.size["R5CR112X76K"] != logcatbuf.DefaultBytes {
		t.Fatalf("not re-applied after a reboot: grows %v size %d", f.grows, f.size["R5CR112X76K"])
	}
	if s := h.logcatStatusFor("R5CR112X76K"); s == nil || s.BootID != "b2" {
		t.Fatalf("status after reboot: %+v", s)
	}
}
