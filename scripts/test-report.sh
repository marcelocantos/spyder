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

# shellcheck source=scripts/test-report-lib.sh
. scripts/test-report-lib.sh

# Per-suite extra flags (e.g. -v for streamed test names + log output).
# Set TEST_FLAGS in the environment to add to every `go test` invocation.
GO_TEST_FLAGS="${TEST_FLAGS:-}"

# Per-suite timeout. A complete run takes ~40s on this host, so 2m is
# plenty of margin without being stuck for 10 minutes (Go's default)
# when a device-side hang takes a test out. -timeout goes before
# TEST_FLAGS so a caller can override with e.g. TEST_FLAGS='-timeout 10m'.
DEFAULT_TIMEOUT="-timeout 2m"

OUTCOME_BIN=$(mktemp)
trap 'rm -f "$OUTCOME_BIN"' EXIT
GOWORK=off go build -o "$OUTCOME_BIN" ./internal/testreport/cmd

# ── Tier 1: Go unit ──────────────────────────────────────────────────────────
# Hermetic: the live tests gate on SPYDER_LIVE_* env vars at runtime (not a
# build tag), so we must clear them for this invocation — otherwise setting
# SPYDER_LIVE_UDID to enable the live tier below would also run the live
# tests here, double-running them and exposing the unit tier to device
# flakiness (🎯T72.6). The Network tab DOM check is classified from this
# run's JSON: a findChrome skip is its own skipped suite, not a pass.
emit_go_unit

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
# Mac's Wi-Fi). Probes it for real, reads a player log line back through
# logcat, and simulates a one-way failure. A pass requires that simulation
# to have finished; a run of only skips is skipped, not a pass.
# SPYDER_LIVE_WIFI_RECONNECT=1 toggles the device's Wi-Fi as its own suite
# (live-lan-reconnect). Without that variable the report says the radio was
# not toggled. The tier also reads PlayerFPS lines back the way stream_stats
# does (🎯T283), and shrinks then grows the device's logcat buffer (🎯T284);
# SPYDER_LIVE_LOGCAT_REBOOT=1 also reboots it to check the per-boot re-apply.
emit_live_lan

# ── Tier 3: live model appraisal of static owner gates (🎯T149.2) ──────────
# Gated on SPYDER_LIVE_APPRAISE_DEVICE (an Android device alias). Stages the
# Settings app and then the home screen, and needs a working Claudia/Claude
# login for the model.
if [[ -n "${SPYDER_LIVE_APPRAISE_DEVICE:-}" ]]; then
  run_suite live-appraise "go test -timeout 10m $GO_TEST_FLAGS -count=1 -run '^(TestVerifyStaticGateAppraisalLive|TestVerifyPreconditionTaggingLive)$' ./internal/mcp/"
else
  run_suite_skipped live-appraise "set SPYDER_LIVE_APPRAISE_DEVICE=<android alias> to run; needs a device and a Claude login"
fi

# ── Tier 3: foldables and two-screen simulators (🎯T296) ─────────────────────
# live-fold folds, half-opens and unfolds a foldable Android emulator
# (SPYDER_LIVE_FOLD_SERIAL, an AVD from pixel_fold / pixel_9_pro_fold /
# pixel_10_pro_fold), screenshots each display and runs the bundled
# fold_cycle script. live-duo screenshots both screens of a booted iPhone Duo
# simulator (SPYDER_LIVE_DUO_UDID) and checks that posture fails closed there.
if [[ -n "${SPYDER_LIVE_FOLD_SERIAL:-}" ]]; then
  run_suite live-fold "go test $DEFAULT_TIMEOUT $GO_TEST_FLAGS -count=1 -run '^TestFoldCycle_Live$' ./internal/mcp/"
else
  run_suite_skipped live-fold "set SPYDER_LIVE_FOLD_SERIAL=<foldable emulator serial> to run"
fi
# live-avd creates a foldable AVD and boots it with the daemon's PATH, which
# has no Android SDK directories (🎯T282), then shuts it down and deletes it.
if [[ -n "${SPYDER_LIVE_AVD_IMAGE:-}" ]]; then
  run_suite live-avd "go test $DEFAULT_TIMEOUT $GO_TEST_FLAGS -count=1 -run '^TestFoldableAVDCreateBoot_Live$' ./internal/simemu/"
else
  run_suite_skipped live-avd "set SPYDER_LIVE_AVD_IMAGE=<installed system image package> to run"
fi
if [[ -n "${SPYDER_LIVE_DUO_UDID:-}" ]]; then
  run_suite live-duo "go test $DEFAULT_TIMEOUT $GO_TEST_FLAGS -count=1 -run '^TestDuoDisplays_Live$' ./internal/mcp/"
else
  run_suite_skipped live-duo "set SPYDER_LIVE_DUO_UDID=<booted iPhone Duo simulator> to run"
fi

# ── Tier 3: idle halt (🎯T308) ───────────────────────────────────────────────
# live-idle boots an emulator (SPYDER_LIVE_IDLE_AVD, an AVD that is not
# running) and two throwaway simulators (SPYDER_LIVE_IDLE_SIM_TYPE, optional
# SPYDER_LIVE_IDLE_SIM_RUNTIME), leaves them idle, and checks that the watcher
# halts the emulator and one simulator while a keep-alive keeps the other up.
if [[ -n "${SPYDER_LIVE_IDLE_AVD:-}" && -n "${SPYDER_LIVE_IDLE_SIM_TYPE:-}" ]]; then
  run_suite live-idle "go test -timeout 15m $GO_TEST_FLAGS -count=1 -run '^TestIdleHalt_Live$' ./internal/mcp/"
else
  run_suite_skipped live-idle "set SPYDER_LIVE_IDLE_AVD=<avd> and SPYDER_LIVE_IDLE_SIM_TYPE=<device type> to run"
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
