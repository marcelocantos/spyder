#!/bin/sh
# Start spyder serve under launchd. The released keg only on :3030 —
# a tree-built binary on that port is the double-serve failure in CLAUDE.md.
# Where the owner's daemon-pin tool exists, the released keg runs from its fixed,
# signed copy (~/.local/libexec/pinned/spyder) so macOS privacy grants survive
# `brew upgrade`; elsewhere the Homebrew binary runs as before.
set -e

if [ -z "${HOME:-}" ]; then
  HOME="$(eval echo ~"$(id -un)")"
  export HOME
fi
export USER="${USER:-$(id -un)}"
export PATH="/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:${HOME}/.cargo/bin:${HOME}/.local/bin:${HOME}/.py/bin:${HOME}/go/bin:/usr/bin:/bin:/usr/sbin:/sbin"
# Loopback unless the plist (or the caller) asks for more: a bare ":3030" would
# listen on every interface, and nothing on the listener authenticates callers (🎯T290).
export SPYDER_ADDR="${SPYDER_ADDR:-127.0.0.1:3030}"

if [ "${1:-}" = "--print-addr" ]; then
  echo "$SPYDER_ADDR"
  exit 0
fi

if [ -n "${SPYDER_BIN:-}" ]; then
  BIN="$SPYDER_BIN"
  if [ ! -x "$BIN" ]; then
    echo "spyder: SPYDER_BIN=$BIN is not executable" >&2
    exit 1
  fi
else
  BIN="$(command -v spyder 2>/dev/null || true)"
  if [ -z "$BIN" ] && command -v brew >/dev/null 2>&1; then
    BIN="$(brew --prefix)/opt/spyder/bin/spyder"
  fi
  # macOS keys a privacy grant to a program's real path, and Homebrew's contains the
  # version, so each upgrade asked again; an unanswered dialog blocks /Volumes/Storage.
  if command -v daemon-pin >/dev/null 2>&1 && command -v brew >/dev/null 2>&1 &&
    [ -x "$(brew --prefix)/opt/spyder/bin/spyder" ]; then
    BIN="$(daemon-pin path spyder bin/spyder com.marcelocantos.spyder)"
  fi
  if [ -z "$BIN" ] || [ ! -x "$BIN" ]; then
    echo "spyder: no spyder on PATH and no Homebrew install found." >&2
    echo "spyder: brew install marcelocantos/tap/spyder" >&2
    exit 1
  fi
fi

if [ "${1:-}" = "--print-bin" ]; then
  echo "$BIN"
  exit 0
fi

# The relay's registration token lives in the login keychain, never in a file,
# and goes only to the default relay: a token loaded for any other relay would
# be sent to whatever host SPYDER_PIGEON_RELAY names (🎯T93.2). The log says
# which way the lookup went and never the value. A failed lookup leaves the
# variable unset, not exported empty; an open relay still works, a restricted
# one refuses the registration and spyder logs that and retries.
# (Orthograph's LaunchAgent runs the same lookup, with its own names.)
# SPYDER_KEYCHAIN_TOOL replaces `security` for launchd_script_test.go only.
DEFAULT_RELAY="https://carrier-pigeon.fly.dev"
if [ -n "${SPYDER_PIGEON_RELAY_TOKEN:-}" ]; then
  echo "spyder: relay token supplied by the environment" >&2
elif [ "${SPYDER_PIGEON_RELAY-$DEFAULT_RELAY}" != "$DEFAULT_RELAY" ]; then
  unset SPYDER_PIGEON_RELAY_TOKEN
  echo "spyder: no relay token loaded (the relay is not $DEFAULT_RELAY)" >&2
elif t="$(timeout 5 "${SPYDER_KEYCHAIN_TOOL:-security}" find-generic-password -s carrier-pigeon-token -a "$USER" -w 2>/dev/null)" && [ -n "$t" ]; then
  SPYDER_PIGEON_RELAY_TOKEN="$t"
  export SPYDER_PIGEON_RELAY_TOKEN
  echo "spyder: relay token loaded from the keychain item carrier-pigeon-token" >&2
else
  unset SPYDER_PIGEON_RELAY_TOKEN
  echo "spyder: NO relay token (keychain item carrier-pigeon-token: lookup failed or empty); registering without one" >&2
fi
unset t

echo "spyder: running $BIN serve (SPYDER_ADDR=$SPYDER_ADDR)" >&2
exec "$BIN" serve
