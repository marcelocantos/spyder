// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package simemu

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Android SDK tools outside PATH (🎯T282). The LaunchAgent daemon's PATH
// does not include the SDK's emulator or cmdline-tools directories, so
// emu_create and emu_boot failed with "not found in PATH" although the SDK
// was installed. A tool on PATH still wins.

// sdkToolPaths lists where an SDK tool lives relative to the SDK root.
var sdkToolPaths = map[string][]string{
	"emulator":   {"emulator/emulator"},
	"avdmanager": {"cmdline-tools/latest/bin/avdmanager", "cmdline-tools/*/bin/avdmanager", "tools/bin/avdmanager"},
}

// sdkRoots are the Android SDK roots to look in, in order: ANDROID_HOME,
// ANDROID_SDK_ROOT, then Android Studio's default location.
func sdkRoots() []string {
	var roots []string
	for _, env := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if dir := os.Getenv(env); dir != "" {
			roots = append(roots, dir)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, "Library", "Android", "sdk"))
	}
	return roots
}

// sdkTool returns a runnable path for name: from PATH, else from the SDK.
// Names that are not SDK tools are returned as they are.
func sdkTool(name string) (string, error) {
	rel, isSDK := sdkToolPaths[name]
	if p, err := exec.LookPath(name); err == nil || !isSDK {
		if err != nil {
			return name, nil
		}
		return p, nil
	}
	var looked []string
	for _, root := range sdkRoots() {
		for _, r := range rel {
			pattern := filepath.Join(root, r)
			matches, _ := filepath.Glob(pattern)
			for _, m := range matches {
				if fi, err := os.Stat(m); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
					return m, nil
				}
			}
			looked = append(looked, pattern)
		}
	}
	return "", fmt.Errorf("%s not found on PATH or in the Android SDK (looked in %s); set ANDROID_HOME to the SDK root", name, strings.Join(looked, ", "))
}
