// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"strings"
	"testing"
)

// 🎯T268.2 / audit D3: serve's help, the agents guide, and the MCP
// registration note describe the LaunchAgent's loopback bind.
func TestServeHelpDescribesLaunchAgentLoopback(t *testing.T) {
	mainGo, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	help := usageText(string(mainGo))
	for _, want := range []string{
		"Default bind is 127.0.0.1:3030 (loopback)",
		"SPYDER_ADDR=127.0.0.1:3030",
		"SPYDER_ADDR=:3030 or",
		"--addr :3030 is an explicit LAN bind",
		"brew services must stay stopped",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("serve help missing %q", want)
		}
	}
	if strings.Contains(help, `SPYDER_ADDR=":3030"`) {
		t.Error("serve help still says the Homebrew service sets SPYDER_ADDR=\":3030\"")
	}

	guide, err := os.ReadFile("agents-guide.md")
	if err != nil {
		t.Fatal(err)
	}
	section := between(string(guide), "### LaunchAgent bind", "### Cancelling")
	flat := strings.Join(strings.Fields(section), " ")
	for _, want := range []string{"daemon-pin", "~/.local/libexec/pinned/spyder/", "127.0.0.1:3030"} {
		if !strings.Contains(flat, want) {
			t.Errorf("LaunchAgent section missing %q", want)
		}
	}
	if strings.Contains(flat, "brew services restart") {
		t.Error("LaunchAgent section tells the reader to restart with brew services")
	}

	claude, err := os.ReadFile("CLAUDE.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(claude), "points at the brew daemon") {
		t.Error("CLAUDE.md still says the MCP snippet points at the brew daemon")
	}
	if !strings.Contains(string(claude), "the LaunchAgent on loopback") {
		t.Error("CLAUDE.md MCP registration note does not name the LaunchAgent")
	}
}

func usageText(mainGo string) string {
	i := strings.Index(mainGo, "Serve:")
	if i < 0 {
		return ""
	}
	rest := mainGo[i:]
	j := strings.Index(rest, "\nRun:")
	if j < 0 {
		return rest
	}
	return rest[:j]
}

func between(text, start, end string) string {
	i := strings.Index(text, start)
	if i < 0 {
		return ""
	}
	rest := text[i:]
	j := strings.Index(rest, end)
	if j < 0 {
		return rest
	}
	return rest[:j]
}
