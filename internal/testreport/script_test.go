// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package testreport

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func runBash(t *testing.T, root, script string) string {
	t.Helper()
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash: %v\n%s", err, out)
	}
	return string(out)
}

func TestPipedGoTestFailureIsNotAPass(t *testing.T) {
	root := moduleRoot(t)
	out := runBash(t, root, `
set -euo pipefail
suite_results=()
run_suite_skipped() { :; }
. scripts/test-report-lib.sh
# pipefail would hide a regression to $?, because $? is then the last
# non-zero stage. The helper has to read PIPESTATUS even without it.
set +o pipefail
tmp=$(mktemp)
run_piped_go_test 'printf "%s\n" "{\"Action\":\"output\",\"Output\":\"hello\\n\"}"; exit 1' "$tmp"
rm -f "$tmp"
printf 'PIPE_RC=%s\n' "$PIPE_RC"
`)
	if !strings.Contains(out, "hello") {
		t.Fatalf("human output missing:\n%s", out)
	}
	if !strings.Contains(out, "PIPE_RC=1") {
		t.Fatalf("piped go test failure was lost (jq is the last pipeline stage):\n%s", out)
	}
}

func suiteEntries(t *testing.T, out string) []map[string]any {
	t.Helper()
	const marker = "RESULT_JSON\n"
	i := strings.LastIndex(out, marker)
	if i < 0 {
		t.Fatalf("no RESULT_JSON marker:\n%s", out)
	}
	var entries []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out[i+len(marker):])), &entries); err != nil {
		t.Fatalf("suites JSON: %v\n%s", err, out)
	}
	return entries
}

func TestEmitLiveLANDoesNotPassASkipOrAnUntoggledRadio(t *testing.T) {
	root := moduleRoot(t)
	out := runBash(t, root, `
set -euo pipefail
suite_results=()
run_suite_skipped() {
  local name="$1" reason="$2"
  local entry
  entry=$(jq -n --arg name "$name" --arg reason "$reason" '{name:$name,status:"skipped",reason:$reason}')
  suite_results+=("$entry")
}
. scripts/test-report-lib.sh
classify_json() {
  case "$1" in
    live-lan) printf '%s\n' '{"status":"pass"}' ;;
    *) printf '%s\n' '{"status":"skipped","reason":"set SPYDER_LIVE_WIFI_RECONNECT=1 to toggle the device Wi-Fi"}' ;;
  esac
}
run_piped_go_test() {
  printf '%s\n' '{}' > "$2"
  PIPE_RC=${STUB_RC:-0}
}
DEFAULT_TIMEOUT="-timeout 2m"
GO_TEST_FLAGS=""
export SPYDER_LIVE_ANDROID_SERIAL=R58T61ER0ZB
unset SPYDER_LIVE_WIFI_RECONNECT
STUB_RC=1 emit_live_lan
echo RESULT_JSON
printf '%s\n' "${suite_results[@]}" | jq -c -s '.'
`)
	var sawLAN, sawReconnect bool
	for _, entry := range suiteEntries(t, out) {
		name, _ := entry["name"].(string)
		status, _ := entry["status"].(string)
		reason, _ := entry["reason"].(string)
		switch name {
		case "live-lan":
			sawLAN = true
			if status != "fail" {
				t.Fatalf("live-lan with a failing go test: %+v, want fail", entry)
			}
		case "live-lan-reconnect":
			sawReconnect = true
			if status != "skipped" || !strings.Contains(reason, "not toggled") {
				t.Fatalf("reconnect without SPYDER_LIVE_WIFI_RECONNECT: %+v", entry)
			}
		}
	}
	if !sawLAN || !sawReconnect {
		t.Fatalf("missing suites:\n%s", out)
	}
}

func TestEmitLiveLANSkipOnlyIsNotAPass(t *testing.T) {
	root := moduleRoot(t)
	out := runBash(t, root, `
set -euo pipefail
suite_results=()
run_suite_skipped() {
  local name="$1" reason="$2"
  entry=$(jq -n --arg name "$name" --arg reason "$reason" '{name:$name,status:"skipped",reason:$reason}')
  suite_results+=("$entry")
}
. scripts/test-report-lib.sh
classify_json() {
  printf '%s\n' '{"status":"skipped","reason":"one-way simulation did not finish"}'
}
run_piped_go_test() {
  printf '%s\n' '{}' > "$2"
  PIPE_RC=0
}
DEFAULT_TIMEOUT="-timeout 2m"
GO_TEST_FLAGS=""
export SPYDER_LIVE_ANDROID_SERIAL=R58T61ER0ZB
export SPYDER_LIVE_WIFI_RECONNECT=1
emit_live_lan
echo RESULT_JSON
printf '%s\n' "${suite_results[@]}" | jq -c -s '.'
`)
	for _, entry := range suiteEntries(t, out) {
		name, _ := entry["name"].(string)
		status, _ := entry["status"].(string)
		reason, _ := entry["reason"].(string)
		if status == "pass" {
			t.Fatalf("a skipped live-lan case was recorded as a pass: %+v", entry)
		}
		if name == "live-lan" && !strings.Contains(reason, "one-way") {
			t.Fatalf("live-lan skip reason: %+v", entry)
		}
	}
}

func TestEmitGoUnitDoesNotTreatASkippedNetworkDOMCheckAsRun(t *testing.T) {
	root := moduleRoot(t)
	out := runBash(t, root, `
set -euo pipefail
suite_results=()
run_suite_skipped() {
  local name="$1" reason="$2"
  entry=$(jq -n --arg name "$name" --arg reason "$reason" '{name:$name,status:"skipped",reason:$reason}')
  suite_results+=("$entry")
}
. scripts/test-report-lib.sh
classify_json() {
  printf '%s\n' '{"status":"skipped","reason":"findChrome skipped TestDashboard_NetworkTabInRealBrowser inside go-unit; the Network tab DOM was not checked (no Chrome)"}'
}
run_piped_go_test() {
  printf '%s\n' '{}' > "$2"
  PIPE_RC=0
}
DEFAULT_TIMEOUT="-timeout 2m"
GO_TEST_FLAGS=""
emit_go_unit
echo RESULT_JSON
printf '%s\n' "${suite_results[@]}" | jq -c -s '.'
`)
	var sawUnit, sawDOM bool
	for _, entry := range suiteEntries(t, out) {
		name, _ := entry["name"].(string)
		status, _ := entry["status"].(string)
		cmd, _ := entry["cmd"].(string)
		reason, _ := entry["reason"].(string)
		switch name {
		case "go-unit":
			sawUnit = true
			if status != "pass" {
				t.Fatalf("go-unit: %+v", entry)
			}
			if !strings.Contains(cmd, "-json") || !strings.Contains(cmd, "SPYDER_LIVE_WIFI_RECONNECT") {
				t.Fatalf("go-unit command: %s", cmd)
			}
		case "network-dom":
			sawDOM = true
			if status != "skipped" || !strings.Contains(reason, "not checked") {
				t.Fatalf("network DOM skip was treated as a run: %+v", entry)
			}
		}
	}
	if !sawUnit || !sawDOM {
		t.Fatalf("missing suites:\n%s", out)
	}
}

func TestUnitEnvironmentIsolatesLiveWiFi(t *testing.T) {
	dir := t.TempDir()
	// Stand in for go itself so even a broken scrub cannot touch a phone.
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\nif env | grep -q '^SPYDER_LIVE_WIFI_'; then exit 19; fi\necho '{}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{"SERIAL", "APK", "RECONNECT"} {
		t.Setenv("SPYDER_LIVE_WIFI_"+name, "inherited")
	}
	runBash(t, moduleRoot(t), `
set -euo pipefail
suite_results=()
. scripts/test-report-lib.sh
classify_json() { echo '{"status":"pass"}'; }
DEFAULT_TIMEOUT=""
GO_TEST_FLAGS=""
emit_go_unit
echo "${suite_results[0]}" | jq -e '.status=="pass"'
`)
}

func TestTestReportScriptUsesTheClassifiers(t *testing.T) {
	root := moduleRoot(t)
	script, err := os.ReadFile(filepath.Join(root, "scripts/test-report.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(script)
	if strings.Contains(text, "run_suite live-lan") {
		t.Fatal("live-lan is still recorded from go test's exit status")
	}
	for _, want := range []string{"emit_go_unit", "emit_live_lan", ". scripts/test-report-lib.sh"} {
		if !strings.Contains(text, want) {
			t.Fatalf("scripts/test-report.sh missing %s", want)
		}
	}
	lib, err := os.ReadFile(filepath.Join(root, "scripts/test-report-lib.sh"))
	if err != nil {
		t.Fatal(err)
	}
	libText := string(lib)
	for _, want := range []string{
		"PIPESTATUS[0]",
		"classify_json live-lan",
		"classify_json network-dom",
		"was not toggled",
		"TestReconnectAndroid_Live",
	} {
		if !strings.Contains(libText, want) {
			t.Fatalf("scripts/test-report-lib.sh missing %s", want)
		}
	}
}

func TestCmdClassifiesSkipOnlyLiveLAN(t *testing.T) {
	root := moduleRoot(t)
	bin := filepath.Join(t.TempDir(), "testreport")
	build := exec.Command("go", "build", "-o", bin, "./internal/testreport/cmd")
	build.Dir = root
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := exec.Command(bin, "-kind", "live-lan")
	run.Stdin = strings.NewReader(string(lines(
		ev("skip", "TestProbeAndroid_Live", ""),
		ev("skip", "TestProbeAndroidOneWay_Live", ""),
		ev("pass", "", ""),
	)))
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("cmd: %v\n%s", err, out)
	}
	var got Result
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "skipped" || !strings.Contains(got.Reason, "one-way") {
		t.Fatalf("cmd result: %+v", got)
	}
}
