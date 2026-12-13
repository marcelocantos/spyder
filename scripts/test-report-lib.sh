# Copyright 2026 Marcelo Cantos
# SPDX-License-Identifier: Apache-2.0
#
# Helpers for scripts/test-report.sh. Sourced, not executed.
# The caller has set -euo pipefail, has initialised suite_results, and
# has defined run_suite_skipped. OUTCOME_BIN classifies go test -json.

# run_piped_go_test runs cmd, tees its stdout to tmp, and prints the
# human lines from go test -json. PIPE_RC is the test command's status.
# The pipeline's own status is jq's, which is 0 when it merely prints,
# so a failing go test must be read from PIPESTATUS.
run_piped_go_test() {
  local cmd="$1" tmp="$2"
  local rc had_e=0
  case $- in *e*) had_e=1 ;; esac
  set +e
  bash -c "$cmd" | tee "$tmp" | jq -rj 'select(.Action=="output") | .Output'
  rc=${PIPESTATUS[0]}
  if [[ "$had_e" -eq 1 ]]; then
    set -e
  fi
  PIPE_RC=$rc
}

# record_finished appends a pass or fail entry. duration is seconds.
record_finished() {
  local name="$1" status="$2" cmd="$3" duration="$4" reason="${5:-}"
  local entry
  entry=$(jq -n \
    --arg name "$name" \
    --arg cmd "$cmd" \
    --argjson duration_s "$duration" \
    --arg status "$status" \
    '{name: $name, cmd: $cmd, duration_s: $duration_s, status: $status}')
  suite_results+=("$entry")
  echo "── test-report: $name → $status${reason:+ ($reason)} (${duration}s) ──"
  echo
}

# classify_json reads go test -json on stdin and prints a status object.
classify_json() {
  local kind="$1" name="${2:-}"
  if [[ -n "$name" ]]; then
    "$OUTCOME_BIN" -kind "$kind" -name "$name"
  else
    "$OUTCOME_BIN" -kind "$kind"
  fi
}

# force_fail_on_pipe_error overrides a non-fail classification when the
# test command itself exited non-zero.
force_fail_on_pipe_error() {
  local status="$1" reason="$2"
  if [[ "$PIPE_RC" -ne 0 && "$status" != "fail" ]]; then
    status=fail
    reason="go test exited $PIPE_RC"
  fi
  printf '%s\n' "$status"
  printf '%s\n' "$reason"
}

# apply_classification records status from a classifier object, unless
# the piped go test exited non-zero.
apply_classification() {
  local name="$1" cmd="$2" duration="$3" result="$4"
  local status reason forced
  status=$(printf '%s\n' "$result" | jq -r .status)
  reason=$(printf '%s\n' "$result" | jq -r '.reason // ""')
  forced=$(force_fail_on_pipe_error "$status" "$reason")
  status=$(printf '%s\n' "$forced" | sed -n '1p')
  reason=$(printf '%s\n' "$forced" | sed -n '2p')
  if [[ "$status" == "skipped" ]]; then
    run_suite_skipped "$name" "$reason"
  else
    record_finished "$name" "$status" "$cmd" "$duration" "$reason"
  fi
}

emit_go_unit() {
  local cmd tmp started duration result
  cmd="env -u SPYDER_LIVE_UDID -u SPYDER_LIVE_UDIDS -u SPYDER_LIVE_BUNDLE_ID -u SPYDER_LIVE_WEDGE -u SPYDER_LIVE_ANDROID_SERIAL -u SPYDER_LIVE_WIFI_SERIAL -u SPYDER_LIVE_WIFI_APK -u SPYDER_LIVE_WIFI_RECONNECT -u SPYDER_LIVE_APPRAISE_DEVICE -u SPYDER_LIVE_FOLD_SERIAL -u SPYDER_LIVE_DUO_UDID -u SPYDER_LIVE_AVD_IMAGE -u SPYDER_LIVE_IDLE_AVD -u SPYDER_LIVE_IDLE_SIM_TYPE -u SPYDER_LIVE_IDLE_SIM_RUNTIME go test -json $DEFAULT_TIMEOUT $GO_TEST_FLAGS ./... github.com/danielpaulus/go-ios/ios/installationproxy"
  tmp=$(mktemp)
  echo "── test-report: running go-unit ──"
  started=$(date +%s)
  run_piped_go_test "$cmd" "$tmp"
  duration=$(($(date +%s) - started))
  if [[ "$PIPE_RC" -ne 0 ]]; then
    record_finished go-unit fail "$cmd" "$duration" "go test exited $PIPE_RC"
  else
    record_finished go-unit pass "$cmd" "$duration"
  fi
  result=$(classify_json network-dom < "$tmp")
  rm -f "$tmp"
  # The DOM check's own status, taken from the same JSON. A skip here is
  # not a pass of go-unit's neighbour; go-unit can pass while this did
  # not run. Reset PIPE_RC so a unit-test failure is not also stamped
  # onto a DOM classification that already says fail or skipped.
  PIPE_RC=0
  apply_classification network-dom "classified from go-unit JSON: TestDashboard_NetworkTabInRealBrowser" 0 "$result"
}

emit_live_lan() {
  if [[ -z "${SPYDER_LIVE_ANDROID_SERIAL:-}" ]]; then
    run_suite_skipped live-lan "set SPYDER_LIVE_ANDROID_SERIAL=<serial> to run; needs a USB-attached Android device on the Mac's Wi-Fi"
    run_suite_skipped live-lan-reconnect "set SPYDER_LIVE_ANDROID_SERIAL and SPYDER_LIVE_WIFI_RECONNECT=1 to toggle the device's Wi-Fi; it was not toggled"
    return
  fi
  local cmd tmp started duration result
  # -p 1: these packages share one device. logcatbuf's test resizes the
  # logcat buffer, which drops lines streamstats' test has just written.
  cmd="go test -json -p 1 $DEFAULT_TIMEOUT $GO_TEST_FLAGS -count=1 -run '_Live$' -skip '^TestReconnectAndroid_Live$' ./internal/lanprobe/ ./internal/streamstats/ ./internal/logcatbuf/"
  tmp=$(mktemp)
  echo "── test-report: running live-lan ──"
  started=$(date +%s)
  run_piped_go_test "$cmd" "$tmp"
  duration=$(($(date +%s) - started))
  result=$(classify_json live-lan < "$tmp")
  rm -f "$tmp"
  apply_classification live-lan "$cmd" "$duration" "$result"

  if [[ -z "${SPYDER_LIVE_WIFI_RECONNECT:-}" ]]; then
    run_suite_skipped live-lan-reconnect "SPYDER_LIVE_WIFI_RECONNECT is not set, so the device's Wi-Fi was not toggled"
    return
  fi
  cmd="go test -json $DEFAULT_TIMEOUT $GO_TEST_FLAGS -count=1 -run '^TestReconnectAndroid_Live$' ./internal/lanprobe/"
  tmp=$(mktemp)
  echo "── test-report: running live-lan-reconnect ──"
  started=$(date +%s)
  run_piped_go_test "$cmd" "$tmp"
  duration=$(($(date +%s) - started))
  result=$(classify_json test TestReconnectAndroid_Live < "$tmp")
  rm -f "$tmp"
  apply_classification live-lan-reconnect "$cmd" "$duration" "$result"
}
