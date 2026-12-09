#!/usr/bin/env bash
# Create the GitHub release from dist/, update the Homebrew tap, upgrade locally.
# Run after `make pre-release` and `scripts/release-package.sh`.
#
# After brew upgrade it restarts the LaunchAgent daemon (`launchctl
# kickstart -k gui/$UID/com.marcelocantos.spyder`, never `brew services`;
# see CLAUDE.md) and verifies the MCP endpoint serves the new version.
set -euo pipefail
source "$(dirname "$0")/release-common.sh"

DAEMON_PORT=3030
DAEMON_LABEL=com.marcelocantos.spyder
DAEMON_READY_ATTEMPTS=20

NOTES_FILE=""
SKIP_TAP=false
SKIP_BREW=false
VERSION_ARG=""

usage() {
	echo "usage: $0 [version] [--notes FILE] [--skip-tap] [--skip-brew]" >&2
	exit 2
}

while [[ $# -gt 0 ]]; do
	case "$1" in
	--notes)
		NOTES_FILE=$2
		shift 2
		;;
	--skip-tap)
		SKIP_TAP=true
		shift
		;;
	--skip-brew)
		SKIP_BREW=true
		shift
		;;
	-h | --help)
		usage
		;;
	-*)
		echo "unknown argument: $1" >&2
		usage
		;;
	*)
		if [[ -n "$VERSION_ARG" ]]; then
			echo "version already set to ${VERSION_ARG}" >&2
			usage
		fi
		VERSION_ARG=$1
		shift
		;;
	esac
done

VERSION="$(resolve_version "$VERSION_ARG")"
TAG="v${VERSION}"
ASSET="dist/spyder-${VERSION}-darwin-arm64.tar.gz"

require_gh

[[ -f "$ASSET" ]] || {
	echo "missing $ASSET — run scripts/release-package.sh ${VERSION} first" >&2
	exit 1
}

if gh release view "$TAG" >/dev/null 2>&1; then
	echo "release-publish: ${TAG} already exists on GitHub" >&2
	exit 1
fi

notes_tmp=""
if [[ -z "$NOTES_FILE" ]]; then
	notes_tmp="$(mktemp)"
	NOTES_FILE="$notes_tmp"
	if prev="$(git describe --tags --abbrev=0 2>/dev/null)"; then
		git log "${prev}..HEAD" --pretty=format:'- %s' >"$NOTES_FILE" || true
	fi
	[[ -s "$NOTES_FILE" ]] || echo "Release ${TAG}." >"$NOTES_FILE"
fi

trap 'rm -f "$notes_tmp"' EXIT

echo "release-publish: creating ${TAG} …" >&2
gh release create "$TAG" --title "$TAG" --notes-file "$NOTES_FILE" "$ASSET"
git fetch --tags

if [[ "$SKIP_TAP" == false ]]; then
	"$ROOT/scripts/release-tap.sh" "$TAG"
fi

if [[ "$SKIP_BREW" == false ]]; then
	echo "release-publish: brew upgrade …" >&2
	brew update
	brew upgrade marcelocantos/tap/spyder 2>/dev/null || brew install marcelocantos/tap/spyder
	installed_spyder="$(brew --prefix marcelocantos/tap/spyder)/bin/spyder"
	got="$("$installed_spyder" --version 2>/dev/null || true)"
	if [[ "$got" != "spyder $TAG" && "$got" != "$TAG" && "$got" != "$VERSION" ]]; then
		echo "release-publish: expected ${installed_spyder} --version ${TAG}, got ${got:-<missing>}" >&2
		exit 1
	fi
	echo "release-publish: brew is ${got}" >&2

	# The daemon is the product's interface: brew upgrade only replaces the
	# binary on disk, so restart the LaunchAgent and confirm the process
	# answering MCP on :3030 reports the new version (CLAUDE.md: the
	# LaunchAgent owns the port, never brew services).
	daemon_service="gui/$(id -u)/${DAEMON_LABEL}"
	if command -v launchctl >/dev/null 2>&1 && launchctl print "$daemon_service" >/dev/null 2>&1; then
		# A restart kills every device run talking to :3030 (CLAUDE.md,
		# "Restarts and lab runs"). Wait until no other cv job holds the lab
		# pool. A release queued in the lab pool holds it itself
		# (CV_JOB_ID), which must not count, or it waits forever.
		if command -v cv >/dev/null 2>&1; then
			while cv -pools -json 2>/dev/null | python3 -c '
import json, os, sys
me = os.environ.get("CV_JOB_ID", "")
pools = json.load(sys.stdin)
others = [h for p in pools if p["name"] == "lab" for h in p["holders"] if str(h.get("job_id")) != me]
sys.exit(0 if others else 1)
'; do
				echo "release-publish: a cv lab job is running; waiting 30 s before restarting spyder …" >&2
				sleep 30
			done
		fi
		echo "release-publish: launchctl kickstart -k ${daemon_service} …" >&2
		launchctl kickstart -k "$daemon_service" >&2
		pid=""
		for _ in $(seq 1 "$DAEMON_READY_ATTEMPTS"); do
			pid="$(launchctl list | awk -v l="$DAEMON_LABEL" '$3 == l && $1 != "-" { print $1 }')"
			[[ -n "$pid" ]] && break
			sleep 1
		done
		if [[ -z "$pid" ]]; then
			echo "release-publish: spyder did not come back: ${DAEMON_LABEL} has no pid" >&2
			exit 1
		fi
		status="${DAEMON_LABEL} running, pid ${pid}"
		served=""
		for _ in $(seq 1 "$DAEMON_READY_ATTEMPTS"); do
			served="$(curl -s --max-time 2 -X POST "http://127.0.0.1:${DAEMON_PORT}/mcp" \
				-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
				-d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"release-publish","version":"0"}}}' |
				jq -r '.result.serverInfo.version // empty' 2>/dev/null || true)"
			[[ -n "$served" ]] && break
			sleep 1
		done
		if [[ "$served" != "$TAG" ]]; then
			echo "release-publish: daemon on :${DAEMON_PORT} reports ${served:-<no answer>}, expected ${TAG}" >&2
			echo "  ${status}" >&2
			exit 1
		fi
		echo "release-publish: daemon ${status}; MCP on :${DAEMON_PORT} serves ${served}" >&2
	else
		echo "release-publish: no ${DAEMON_LABEL} LaunchAgent loaded; restart your daemon (launchd/install.sh or launchctl kickstart -k, not brew services)" >&2
	fi
fi

echo "release-publish: ${TAG} → https://github.com/marcelocantos/spyder/releases/tag/${TAG}"
