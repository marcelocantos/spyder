// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"slices"
	"testing"
)

func extrasMap(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i+2 < len(args)+0; i += 3 {
		if args[i] != "--es" {
			return nil
		}
		out[args[i+1]] = args[i+2]
	}
	return out
}

// Every launch is stamped, and the stamp is fresh each time: an app that
// sees the same stamp twice knows Android relaunched its task.
func TestLaunchExtrasStampEachLaunch(t *testing.T) {
	env := map[string]string{"SPYDER_APP_CHANNEL": "127.0.0.1:4100", "GE_IAP_MODE": "local"}
	a := launchExtras(env)
	b := launchExtras(env)
	ea, eb := extrasMap(a), extrasMap(b)
	if len(ea) != 3 || ea["SPYDER_APP_CHANNEL"] != "127.0.0.1:4100" || ea["GE_IAP_MODE"] != "local" {
		t.Fatalf("extras = %v", a)
	}
	if ea[LaunchIDExtra] == "" || ea[LaunchIDExtra] == eb[LaunchIDExtra] {
		t.Fatalf("stamps %q and %q must be set and differ", ea[LaunchIDExtra], eb[LaunchIDExtra])
	}
	if len(ea[LaunchIDExtra]) != 32 {
		t.Fatalf("stamp %q is not 128 bits of hex", ea[LaunchIDExtra])
	}
}

// A caller cannot choose the stamp, and the order is stable.
func TestLaunchExtrasIgnoreACallersStamp(t *testing.T) {
	args := launchExtras(map[string]string{LaunchIDExtra: "mine", "A": "1", "B": "2"})
	e := extrasMap(args)
	if e[LaunchIDExtra] == "mine" || e[LaunchIDExtra] == "" {
		t.Fatalf("caller's stamp survived: %v", args)
	}
	if !slices.Equal(args[:6], []string{"--es", "A", "1", "--es", "B", "2"}) {
		t.Fatalf("variables not in name order: %v", args)
	}
}
