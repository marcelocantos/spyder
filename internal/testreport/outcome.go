// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package testreport classifies `go test -json` output for the
// attestation script. go test exits 0 when every selected test skips,
// and a pipe's status is its last stage, so the script cannot trust
// either of those on their own.
package testreport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"
)

// One-way simulation the live-lan suite must have finished before it
// can be recorded as a pass. The Wi-Fi toggle is a different suite.
const (
	oneWayTest     = "TestProbeAndroidOneWay_Live"
	reconnectTest  = "TestReconnectAndroid_Live"
	networkDOMTest = "TestDashboard_NetworkTabInRealBrowser"
)

// Result is how one attestation suite should be recorded.
type Result struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type goTestEvent struct {
	Action string
	Test   string
	Output string
}

func parseGoTest(raw []byte) []goTestEvent {
	var out []goTestEvent
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e goTestEvent
		if err := json.Unmarshal(line, &e); err != nil {
			continue
		}
		out = append(out, e)
	}
	return out
}

func isReconnect(name string) bool {
	return name == reconnectTest || strings.HasPrefix(name, reconnectTest+"/")
}

// ClassifyLiveLAN decides the live-lan suite. A pass requires the
// one-way simulation to have passed and every other selected test,
// except the Wi-Fi toggle, to have passed as well. A run of only skips
// is skipped, not a pass. The toggle is reported by its own suite.
func ClassifyLiveLAN(raw []byte) Result {
	events := parseGoTest(raw)
	for _, e := range events {
		if e.Action == "fail" {
			name := e.Test
			if name == "" {
				name = "package"
			}
			return Result{Status: "fail", Reason: name + " failed"}
		}
	}
	passed := map[string]bool{}
	var skipped []string
	for _, e := range events {
		if e.Test == "" || isReconnect(e.Test) {
			continue
		}
		switch e.Action {
		case "pass":
			passed[e.Test] = true
		case "skip":
			skipped = append(skipped, e.Test)
		}
	}
	if !passed[oneWayTest] {
		return Result{
			Status: "skipped",
			Reason: "one-way simulation did not finish; a live-lan pass requires " + oneWayTest + " to pass",
		}
	}
	if len(skipped) > 0 {
		return Result{
			Status: "skipped",
			Reason: "live-lan did not finish every test: " + strings.Join(skipped, ", "),
		}
	}
	return Result{Status: "pass"}
}

// ClassifyTest decides one named test. A skip, or the test not appearing
// at all, is skipped rather than a pass.
func ClassifyTest(raw []byte, name string) Result {
	if name == "" {
		return Result{Status: "fail", Reason: "no test name"}
	}
	var outputs []string
	var sawPass, sawFail, sawSkip, saw bool
	for _, e := range parseGoTest(raw) {
		if e.Test != name && !strings.HasPrefix(e.Test, name+"/") {
			continue
		}
		saw = true
		switch e.Action {
		case "pass":
			if e.Test == name {
				sawPass = true
			}
		case "fail":
			sawFail = true
		case "skip":
			sawSkip = true
		case "output":
			outputs = append(outputs, e.Output)
		}
	}
	if !saw {
		return Result{Status: "skipped", Reason: name + " did not run"}
	}
	if sawFail {
		return Result{Status: "fail", Reason: name + " failed"}
	}
	if sawSkip || !sawPass {
		return Result{Status: "skipped", Reason: skipReason(strings.Join(outputs, ""))}
	}
	return Result{Status: "pass"}
}

// ClassifyNetworkDOM decides the Network tab's only DOM check. A skip
// inside go-unit, including findChrome finding no browser, is not a pass
// and is not a claim that the check ran.
func ClassifyNetworkDOM(raw []byte) Result {
	r := ClassifyTest(raw, networkDOMTest)
	if r.Status == "pass" || r.Status == "fail" {
		return r
	}
	detail := r.Reason
	if detail == "" {
		detail = "the test did not run"
	}
	return Result{
		Status: "skipped",
		Reason: "findChrome skipped " + networkDOMTest + " inside go-unit; the Network tab DOM was not checked (" + detail + ")",
	}
}

func skipReason(output string) string {
	const marker = "--- SKIP:"
	for _, line := range strings.Split(output, "\n") {
		if i := strings.Index(line, marker); i >= 0 {
			msg := strings.TrimSpace(line[i+len(marker):])
			if msg != "" {
				return msg
			}
		}
	}
	return "the test was skipped"
}
