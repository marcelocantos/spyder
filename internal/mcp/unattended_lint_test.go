// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"os"
	"strings"
	"testing"
)

// The plan executor (pending actions and standing orders) changes a
// device only through device.Mutate, via installOn and launchOn and the
// staged warning: never by calling an adapter's change directly, which
// would skip the final check. 🎯T315.
func TestThePlanExecutorChangesDevicesOnlyThroughMutate(t *testing.T) {
	for _, f := range []string{"pending.go", "standing.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, banned := range []string{".InstallApp(", ".LaunchApp(", ".TerminateApp(", ".UninstallApp(", "InstallAppContext(", "LaunchAppContext(", "TerminateAppContext(", "AndroidWarnApp(", "StageInstall(", "StageLaunch(", "mutatingAdb("} {
			if strings.Contains(string(src), banned) {
				t.Errorf("%s calls %s: the plan executor changes a device only through device.Mutate (installOn, launchOn, the staged warning)", f, strings.TrimSuffix(banned, "("))
			}
		}
	}
	src, _ := os.ReadFile("pending.go")
	if !strings.Contains(string(src), "device.WithUnattended(ctx)") {
		t.Error("runAction does not mark its context unattended, so the adapters cannot enforce the stage rule")
	}
}
