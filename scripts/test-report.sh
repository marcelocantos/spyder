#!/usr/bin/env bash
# Copyright 2026 Marcelo Cantos
# SPDX-License-Identifier: Apache-2.0
#
# Generate TEST-REPORT.json by running every test tier on the current
# tree and recording per-suite outcomes (🎯T26.4).
#
# The report is an attestation: "the engineer ran these tests, here is
# how each tier went." Keeping the report up to date relative to the
# code is the engineer's responsibility; nothing in this script or the
# pre-push hook checks freshness against git history.

set -euo pipefail

cd "$(dirname "$0")/.."

if ! command -v jq >/dev/null 2>&1; then
  echo "test-report: jq is required (brew install jq)." >&2
  exit 1
fi

# Refuse to run on a dirty tree. The report's meaning is "these tests
# ran against this exact tree"; a dirty tree makes that claim incoherent.
# Exception: TEST-REPORT.json itself, since we're about to overwrite it
# and the prior contents (from an earlier completed or killed run)
# don't reflect anything about the tree we're testing.
dirty=$(git status --porcelain | grep -v -E '^.. TEST-REPORT\.json$' || true)
if [[ -n "$dirty" ]]; then
  echo "test-report: refusing to run on a dirty tree. Commit or stash first:" >&2
  echo "$dirty" >&2
  exit 1
fi

host=$(hostname -s)
generated_at=$(date -u +"%Y-%m-%dT%H:%M:%SZ")
head_sha=$(git rev-parse HEAD)

suite_results=()

unit_json=$(mktemp)
unit_skip=$(mktemp)
lan_json=$(mktemp)
trap 'rm -f "$unit_json" "$unit_skip" "$lan_json"' EXIT

run_suite() {
  local name="$1" cmd="$2"
  local started status duration
  echo "── test-report: running $name ──"
  started=$(date +%s)
  if bash -c "$cmd"; then
    status=pass
  else
    status=fail
  fi
  duration=$(($(date +%s) - started))
  local entry
  entry=$(jq -n \
    --arg name "$name" \
    --arg cmd "$cmd" \
    --argjson duration_s "$duration" \
    --arg status "$status" \
    '{name: $name, cmd: $cmd, duration_s: $duration_s, status: $status}')
  suite_results+=("$entry")
  echo "── test-report: $name → $status (${duration}s) ──"
  echo
}

run_suite_skipped() {
  local name="$1" reason="$2"
  local entry
  entry=$(jq -n \
    --arg name "$name" \
    --arg reason "$reason" \
    '{name: $name, status: "skipped", reason: $reason}')
  suite_results+=("$entry")
  echo "── test-report: $name → skipped ($reason) ──"
  echo
}

# Per-suite extra flags (e.g. -v for streamed test names + log output).
# Set TEST_FLAGS in the environment to add to every `go test` invocation.
GO_TEST_FLAGS="${TEST_FLAGS:-}"

# Per-suite timeout. A complete run takes ~40s on this host, so 2m is
# plenty of margin without being stuck for 10 minutes (Go's default)
# when a device-side hang takes a test out. -timeout goes before
# TEST_FLAGS so a caller can override with e.g. TEST_FLAGS='-timeout 10m'.
DEFAULT_TIMEOUT="-timeout 2m"

# ── Tier 1: Go unit ──────────────────────────────────────────────────────────
# Hermetic: the live tests gate on SPYDER_LIVE_* env vars at runtime (not a
# build tag), so we must clear them for this invocation — otherwise setting
# SPYDER_LIVE_UDID to enable the live tier below would also run the live
# tests here, double-running them and exposing the unit tier to device
# flakiness (🎯T72.6).
# -json so a skipped real-browser check is visible. go test still exits
# 0 when that test skips; go-test-status.sh names it, and the suite below
# records the DOM check as skipped rather than part of this pass.
q_unit_json=$(printf '%q' "$unit_json")
q_unit_skip=$(printf '%q' "$unit_skip")
run_suite go-unit "env -u SPYDER_LIVE_UDID -u SPYDER_LIVE_UDIDS -u SPYDER_LIVE_BUNDLE_ID -u SPYDER_LIVE_WEDGE -u SPYDER_LIVE_ANDROID_SERIAL -u SPYDER_LIVE_WIFI_RECONNECT -u SPYDER_LIVE_APPRAISE_DEVICE go test -json $DEFAULT_TIMEOUT $GO_TEST_FLAGS ./... github.com/danielpaulus/go-ios/ios/installationproxy >$q_unit_json && bash scripts/go-test-status.sh $q_unit_json >$q_unit_skip"
if grep -qx 'TestDashboard_NetworkTabInRealBrowser' "$unit_skip"; then
  run_suite_skipped dashboard-network "TestDashboard_NetworkTabInRealBrowser skipped inside go-unit (findChrome); that DOM check did not run"
fi

# ── Pigeon backend against the real relay binary (🎯T93.2) ─────────────────
run_suite pigeon-relay "make -s pigeon-relay-test"

# ── Go module vulnerability scan (ENT-012 / 🎯T132.12) ─────────────────────
# Optional laptop attestation: no go.mod pin; skip closed when govulncheck is absent.
if command -v govulncheck >/dev/null 2>&1; then
  run_suite govulncheck "GOWORK=off govulncheck ./..."
else
  run_suite_skipped govulncheck "install govulncheck (go install golang.org/x/vuln/cmd/govulncheck@latest) to run"
fi

# ── Player wire layout (macOS/C++ — ENT-006 / 🎯T132.6) ─────────────────────
if [[ "$(uname -s)" == Darwin ]]; then
  run_suite player-wire "make check-wire && ./scripts/check-wire-ge-test.sh"
else
  run_suite_skipped player-wire "macOS/C++ player oracle; run make test-report on darwin"
fi

# ── Tier 2: live device tier (go-ios) ────────────────────────────────────────
# Gated on SPYDER_LIVE_UDID. Requires a paired iOS device + the bundled
# `ios tunnel start --userspace` running (spyder spawns it; outside spyder
# you can run `bin/ios tunnel start --userspace` manually).
if [[ -n "${SPYDER_LIVE_UDID:-}" ]]; then
  run_suite live "go test $DEFAULT_TIMEOUT $GO_TEST_FLAGS -run '_Live$' ./internal/device/..."
else
  run_suite_skipped live "set SPYDER_LIVE_UDID=<udid> to run; requires a paired device"
fi

# ── Tier 2b: live simulator boot (🎯T241) ────────────────────────────────────
# Gated on SPYDER_LIVE_SIM_RUNTIME (e.g. "iOS 18.6"). Creates, boots and
# deletes a throwaway simulator, and checks callservicesd is not running.
if [[ -n "${SPYDER_LIVE_SIM_RUNTIME:-}" ]]; then
  run_suite live-sim "go test $DEFAULT_TIMEOUT $GO_TEST_FLAGS -count=1 -run '_Live$' ./internal/simlease/"
else
  run_suite_skipped live-sim "set SPYDER_LIVE_SIM_RUNTIME='iOS 18.6' to run; boots a throwaway simulator"
fi

# ── Tier 2c: live LAN reachability (🎯T260) ──────────────────────────────────
# Gated on SPYDER_LIVE_ANDROID_SERIAL (a USB-attached Android device on the
# Mac's Wi-Fi). A pass is a finished healthy probe and a finished one-way
# simulation. A skip of either is not a pass: go test exits 0 when every
# selected test skips, and go-test-status.sh rejects that.
# SPYDER_LIVE_WIFI_RECONNECT=1 is a separate suite. Left unset, the radio
# is not toggled and the report says skipped.
q_lan_json=$(printf '%q' "$lan_json")
if [[ -n "${SPYDER_LIVE_ANDROID_SERIAL:-}" ]]; then
  run_suite live-lan "go test -json $DEFAULT_TIMEOUT $GO_TEST_FLAGS -count=1 -run '^(TestProbeAndroid_Live|TestProbeAndroidOneWay_Live)$' ./internal/lanprobe/ >$q_lan_json; ec=\$?; bash scripts/go-test-status.sh $q_lan_json TestProbeAndroid_Live TestProbeAndroidOneWay_Live >/dev/null; st=\$?; if [ \$ec -ne 0 ] || [ \$st -ne 0 ]; then exit 1; fi"
else
  run_suite_skipped live-lan "set SPYDER_LIVE_ANDROID_SERIAL=<serial> to run; needs a USB-attached Android device on the Mac's Wi-Fi"
fi
if [[ -n "${SPYDER_LIVE_ANDROID_SERIAL:-}" && -n "${SPYDER_LIVE_WIFI_RECONNECT:-}" ]]; then
  run_suite live-lan-wifi "go test $DEFAULT_TIMEOUT $GO_TEST_FLAGS -count=1 -run '^TestReconnectAndroid_Live$' ./internal/lanprobe/"
else
  run_suite_skipped live-lan-wifi "set SPYDER_LIVE_ANDROID_SERIAL and SPYDER_LIVE_WIFI_RECONNECT=1 to toggle Wi-Fi; a live-lan pass does not include that"
fi

# ── Tier 3: live model appraisal of static owner gates (🎯T149.2) ──────────
# Gated on SPYDER_LIVE_APPRAISE_DEVICE (an Android device alias). Stages the
# Settings app and then the home screen, and needs a working Claudia/Claude
# login for the model.
if [[ -n "${SPYDER_LIVE_APPRAISE_DEVICE:-}" ]]; then
  run_suite live-appraise "go test -timeout 10m $GO_TEST_FLAGS -count=1 -run '^(TestVerifyStaticGateAppraisalLive|TestVerifyPreconditionTaggingLive)$' ./internal/mcp/"
else
  run_suite_skipped live-appraise "set SPYDER_LIVE_APPRAISE_DEVICE=<android alias> to run; needs a device and a Claude login"
fi

# ── Compose overall ──────────────────────────────────────────────────────────
# pass   = every suite passed
# partial = at least one suite skipped, none failed
# fail   = any suite failed
suites_json=$(printf '%s\n' "${suite_results[@]}" | jq -s '.')
any_fail=$(echo "$suites_json" | jq '[.[] | select(.status == "fail")] | length')
any_skip=$(echo "$suites_json" | jq '[.[] | select(.status == "skipped")] | length')
if [[ "$any_fail" != "0" ]]; then
  overall=fail
elif [[ "$any_skip" != "0" ]]; then
  overall=partial
else
  overall=pass
fi

jq -n \
  --arg schema_version 2 \
  --arg generated_at "$generated_at" \
  --arg head_sha "$head_sha" \
  --arg host "$host" \
  --argjson suites "$suites_json" \
  --arg overall "$overall" \
  '{
    schema_version: ($schema_version | tonumber),
    generated_at: $generated_at,
    head_sha: $head_sha,
    host: $host,
    suites: $suites,
    overall: $overall
  }' > TEST-REPORT.json

echo "── test-report: overall=$overall → TEST-REPORT.json ──"
