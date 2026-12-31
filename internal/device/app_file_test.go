// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"strings"
	"testing"
)

func TestCleanContainerRel(t *testing.T) {
	for _, bad := range []string{"", "/etc/passwd", "..", "../x", "files/../../x"} {
		if _, err := cleanContainerRel(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if got, err := cleanContainerRel("files/parity/./player_1.png"); err != nil || got != "files/parity/player_1.png" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestSpyderEnvFile(t *testing.T) {
	got := spyderEnvFile(map[string]string{
		"STREAM_ADDR":              "1.2.3.4:3030",
		"SPYDER_TOUCH_PROBE":       "1",
		"SPYDER_PARITY_SEQ":        "120",
		"SPYDER_BAD":               "a\nb",
		"SPYDER_APP_CHANNEL_TOKEN": "fake-secret",
	})
	want := "SPYDER_PARITY_SEQ=120\nSPYDER_TOUCH_PROBE=1\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if spyderEnvFile(map[string]string{"STREAM_ADDR": "x"}) != "" {
		t.Fatal("no SPYDER_ keys should give no file")
	}
}

func TestLaunchDiagnostics(t *testing.T) {
	for _, args := range [][]string{{"--environment-variables", `{"SPYDER_APP_CHANNEL_TOKEN":"fixture"}`}, launchExtras(map[string]string{"SPYDER_APP_CHANNEL_TOKEN": "fixture"})} {
		safe, detail := launchDiagnostics(args, "echo fixture")
		if strings.Contains(strings.Join(safe, " ")+detail, "fixture") {
			t.Error("launch credential in diagnostic")
		}
	}
}
