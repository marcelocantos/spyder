// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package testreport

import (
	"encoding/json"
	"strings"
	"testing"
)

func lines(events ...string) []byte {
	return []byte(strings.Join(events, "\n") + "\n")
}

func ev(action, test, output string) string {
	b, err := json.Marshal(struct {
		Action string `json:"Action"`
		Test   string `json:"Test,omitempty"`
		Output string `json:"Output,omitempty"`
	}{action, test, output})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestClassifyLiveLANRequiresAFinishedOneWay(t *testing.T) {
	onlySkips := lines(
		ev("skip", "TestProbeAndroid_Live", ""),
		ev("skip", "TestProbeAndroidOneWay_Live", ""),
		ev("skip", "TestReconnectAndroid_Live", ""),
		ev("pass", "", ""),
	)
	got := ClassifyLiveLAN(onlySkips)
	if got.Status != "skipped" || !strings.Contains(got.Reason, "one-way") {
		t.Fatalf("skip-only live-lan: %+v, want skipped because the one-way simulation did not finish", got)
	}

	oneWaySkipped := lines(
		ev("pass", "TestProbeAndroid_Live", ""),
		ev("skip", "TestProbeAndroidOneWay_Live", ""),
		ev("pass", "TestPlayerLogReadBack_Live", ""),
		ev("pass", "TestApply_Live", ""),
		ev("skip", "TestReconnectAndroid_Live", ""),
	)
	got = ClassifyLiveLAN(oneWaySkipped)
	if got.Status == "pass" {
		t.Fatal("live-lan passed without a finished one-way simulation")
	}

	finished := lines(
		ev("pass", "TestProbeAndroid_Live", ""),
		ev("pass", "TestProbeAndroidOneWay_Live", ""),
		ev("pass", "TestPlayerLogReadBack_Live", ""),
		ev("pass", "TestApply_Live", ""),
		ev("skip", "TestReconnectAndroid_Live", ""),
	)
	got = ClassifyLiveLAN(finished)
	if got.Status != "pass" {
		t.Fatalf("finished one-way with the toggle ignored: %+v, want pass", got)
	}

	failed := lines(
		ev("pass", "TestProbeAndroidOneWay_Live", ""),
		ev("fail", "TestApply_Live", ""),
	)
	got = ClassifyLiveLAN(failed)
	if got.Status != "fail" || !strings.Contains(got.Reason, "TestApply_Live") {
		t.Fatalf("failure: %+v", got)
	}
}

func TestClassifyTestSkipIsNotAPass(t *testing.T) {
	raw := lines(
		ev("output", "TestReconnectAndroid_Live", "--- SKIP: set SPYDER_LIVE_WIFI_RECONNECT=1 to toggle the device's Wi-Fi\n"),
		ev("skip", "TestReconnectAndroid_Live", ""),
		ev("pass", "", ""),
	)
	got := ClassifyTest(raw, "TestReconnectAndroid_Live")
	if got.Status != "skipped" || !strings.Contains(got.Reason, "SPYDER_LIVE_WIFI_RECONNECT") {
		t.Fatalf("reconnect skip: %+v", got)
	}
	if got.Status == "pass" {
		t.Fatal("a skipped Wi-Fi toggle was recorded as a pass")
	}
}

func TestClassifyNetworkDOMSkipIsNotARun(t *testing.T) {
	const name = "TestDashboard_NetworkTabInRealBrowser"
	skipped := lines(
		ev("output", name, "--- SKIP: no Chrome/Chromium binary found (set SPYDER_TEST_CHROME); skipping real-browser deep-link test\n"),
		ev("skip", name, ""),
		ev("pass", "", ""),
	)
	got := ClassifyNetworkDOM(skipped)
	if got.Status != "skipped" {
		t.Fatalf("status %s, want skipped", got.Status)
	}
	if !strings.Contains(got.Reason, "not checked") || !strings.Contains(got.Reason, "findChrome") {
		t.Fatalf("reason %q does not say the Network tab DOM was not checked", got.Reason)
	}

	absent := ClassifyNetworkDOM(lines(ev("pass", "TestSomethingElse", "")))
	if absent.Status != "skipped" || !strings.Contains(absent.Reason, "not checked") {
		t.Fatalf("absent test: %+v", absent)
	}

	passed := ClassifyNetworkDOM(lines(ev("pass", name, "")))
	if passed.Status != "pass" {
		t.Fatalf("a finished DOM check: %+v, want pass", passed)
	}
}
