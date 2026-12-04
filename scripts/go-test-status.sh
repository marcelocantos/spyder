#!/usr/bin/env bash
# Copyright 2026 Marcelo Cantos
# SPDX-License-Identifier: Apache-2.0
#
# Classify `go test -json` events. `go test` exits 0 when every selected
# test skips; this script does not.
#
#   go-test-status.sh JSONFILE [REQUIRED_TEST ...]
#
# Exit 0: at least one test passed, none failed, and every REQUIRED_TEST
# passed. Skipped test names are printed, one per line.
# Exit 1: a test failed, the JSON is unreadable, or a REQUIRED_TEST did
# not pass (including when it skipped).
# Exit 2: tests were selected and every one of them skipped.

set -euo pipefail

file=${1:?json file}
shift || true

if ! command -v jq >/dev/null 2>&1; then
  echo "go-test-status: jq is required" >&2
  exit 1
fi
if [[ ! -s "$file" ]]; then
  echo "go-test-status: empty test json: $file" >&2
  exit 1
fi

fail_count=$(jq -s '[.[] | select(.Test != null and .Action == "fail")] | length' "$file")
pass_count=$(jq -s '[.[] | select(.Test != null and .Action == "pass")] | length' "$file")
jq -s -r '
  [ .[] | select(.Test != null) | {t: .Test, a: .Action} ]
  | group_by(.t)
  | map(select(
      any(.[]; .a == "skip")
      and (any(.[]; .a == "pass") | not)
      and (any(.[]; .a == "fail") | not)
    ) | .[0].t)
  | .[]
' "$file"

status=0
if [[ "$fail_count" != "0" ]]; then
  echo "go-test-status: $fail_count test failure(s)" >&2
  status=1
fi
for req in "$@"; do
  got=$(jq -s --arg t "$req" '[.[] | select(.Test == $t and .Action == "pass")] | length' "$file")
  if [[ "$got" == "0" ]]; then
    echo "go-test-status: $req did not pass" >&2
    status=1
  fi
done
if [[ "$status" == "0" && "$pass_count" == "0" ]]; then
  exit 2
fi
exit "$status"
