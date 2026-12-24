// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package simemu

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/testhome"
)

func writeExe(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// The LaunchAgent daemon's PATH has no SDK directories (🎯T282): the tools
// are found under ANDROID_HOME, ANDROID_SDK_ROOT or ~/Library/Android/sdk.
func TestSDKToolOutsidePATH(t *testing.T) {
	sdk := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	testhome.Set(t, t.TempDir())
	t.Setenv("ANDROID_SDK_ROOT", "")
	t.Setenv("ANDROID_HOME", sdk)

	if _, err := sdkTool("emulator"); err == nil || !strings.Contains(err.Error(), filepath.Join(sdk, "emulator", "emulator")) || !strings.Contains(err.Error(), "ANDROID_HOME") {
		t.Fatalf("missing emulator: %v", err)
	}
	writeExe(t, filepath.Join(sdk, "emulator", "emulator"))
	writeExe(t, filepath.Join(sdk, "cmdline-tools", "19.0", "bin", "avdmanager"))
	if p, err := sdkTool("emulator"); err != nil || p != filepath.Join(sdk, "emulator", "emulator") {
		t.Fatalf("emulator: %q %v", p, err)
	}
	if p, err := sdkTool("avdmanager"); err != nil || p != filepath.Join(sdk, "cmdline-tools", "19.0", "bin", "avdmanager") {
		t.Fatalf("avdmanager from a versioned cmdline-tools: %q %v", p, err)
	}
	writeExe(t, filepath.Join(sdk, "cmdline-tools", "latest", "bin", "avdmanager"))
	if p, _ := sdkTool("avdmanager"); p != filepath.Join(sdk, "cmdline-tools", "latest", "bin", "avdmanager") {
		t.Fatalf("latest should win: %q", p)
	}

	// The default SDK location, with no variables set.
	t.Setenv("ANDROID_HOME", "")
	home := t.TempDir()
	testhome.Set(t, home)
	writeExe(t, filepath.Join(home, "Library", "Android", "sdk", "emulator", "emulator"))
	if p, err := sdkTool("emulator"); err != nil || !strings.HasPrefix(p, home) {
		t.Fatalf("default SDK: %q %v", p, err)
	}

	// A tool on PATH wins; other names pass through untouched.
	bin := t.TempDir()
	writeExe(t, filepath.Join(bin, "emulator"))
	t.Setenv("PATH", bin)
	if p, _ := sdkTool("emulator"); p != filepath.Join(bin, "emulator") {
		t.Fatalf("PATH should win: %q", p)
	}
	if p, err := sdkTool("xcrun"); err != nil || p != "xcrun" {
		t.Fatalf("non-SDK name: %q %v", p, err)
	}
}
