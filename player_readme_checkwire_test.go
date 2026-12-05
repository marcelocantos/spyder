// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"strings"
	"testing"
)

// 🎯T268.3 / audit D4: the player README says what root make check-wire
// runs, matching the root Makefile.
func TestPlayerREADMEMatchesRootCheckWire(t *testing.T) {
	readme, err := os.ReadFile("player/README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(readme)
	for _, want := range []string{
		"make -C player check-wire",
		"only the magic and sizeof oracle",
		"make check-wire",
		"make -C player check-blobstore",
		"scripts/check-wire-ge.sh",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("player README missing %q", want)
		}
	}
	makeText, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	wire := between(string(makeText), "check-wire:", "\n# ")
	if !strings.Contains(wire, "check-wire") || !strings.Contains(wire, "check-blobstore") || !strings.Contains(wire, "check-wire-ge.sh") {
		t.Fatalf("root check-wire recipe is not what the README cites:\n%s", wire)
	}
}
