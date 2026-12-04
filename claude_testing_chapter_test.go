// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"strings"
	"testing"
)

// 🎯T267 / audit D1: CLAUDE.md's testing chapter is the gate list agents
// follow. It has to name every suite scripts/test-report.sh runs and the
// freshness check make pre-release actually runs.
func TestCLAUDETestingChapterMatchesReport(t *testing.T) {
	claude, err := os.ReadFile("CLAUDE.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(claude)
	chapter := text
	if i := strings.Index(text, "## Testing"); i >= 0 {
		chapter = text[i:]
		if j := strings.Index(chapter[len("## Testing"):], "\n## "); j >= 0 {
			chapter = chapter[:len("## Testing")+j]
		}
	} else {
		t.Fatal("CLAUDE.md has no ## Testing chapter")
	}
	flat := strings.Join(strings.Fields(chapter), " ")

	for _, want := range []string{
		"go-unit",
		"pigeon-relay",
		"govulncheck",
		"player-wire",
		"check-blobstore",
		"live-sim",
		"live-lan",
		"live-lan-wifi",
		"SPYDER_LIVE_WIFI_RECONNECT",
		"live-appraise",
		"scripts/check-test-report-fresh.sh",
		"overall: partial",
		"player/",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("testing chapter missing %q", want)
		}
	}
	if strings.Contains(flat, "no automated freshness check") || strings.Contains(flat, "better mechanism is TBD") {
		t.Error("testing chapter still says there is no freshness check")
	}

	for _, pkg := range []string{"internal/pigeonback", "internal/lanprobe"} {
		owns := section(text, "## What it owns", "## What it does NOT own")
		arch := section(text, "## Architecture", "## Device Inventory Format")
		if !strings.Contains(owns, pkg) {
			t.Errorf("ownership list missing %s", pkg)
		}
		if !strings.Contains(arch, pkg) {
			t.Errorf("architecture list missing %s", pkg)
		}
	}
}

func section(text, start, end string) string {
	i := strings.Index(text, start)
	if i < 0 {
		return ""
	}
	rest := text[i:]
	j := strings.Index(rest[len(start):], "\n"+end)
	if j < 0 {
		return rest
	}
	return rest[:len(start)+j]
}
