#!/usr/bin/env bash
# codesign-spyder.sh — sign spyder CLI and packaged macOS binaries (🎯T133.1).
#
# Keychain ACLs bind to the code signature. Ad-hoc (`codesign -s -`) and
# unsigned Homebrew CDHash churn re-prompt on every rebuild. This script
# signs with a stable Developer ID Application (or fallback Apple Development)
# identity and forces the requested reverse-DNS identifier (default:
# com.marcelocantos.spyder).
#
# marcelocantos tap releases sign under Canticode Pty Ltd (N29CRQ669R).
# Override the team with SPYDER_CODESIGN_TEAM_ID if needed. (Squz/Minicades
# store-ship identities in internal/ship and player/ios are unchanged — this
# script covers spyder's CLI and packaged macOS helpers only.)
#
# Usage:
#   ./scripts/codesign-spyder.sh [path-to-binary] [identifier]
#   SPYDER_CODESIGN_IDENTITY="Developer ID Application: …" ./scripts/codesign-spyder.sh
set -euo pipefail

# atomic-install calls this script on the unpublished temp file. The outer
# invocation only publishes, so codesign never rewrites the live inode.
if [[ "${SPYDER_SIGNING_STAGE:-}" == "1" ]]; then
  BIN="${1:?}"
  BUNDLE_ID="${SPYDER_SIGN_ID:?}"
else
  BIN="${1:-bin/spyder}"
  BUNDLE_ID="${2:-com.marcelocantos.spyder}"
fi
TEAM_ID="${SPYDER_CODESIGN_TEAM_ID:-N29CRQ669R}"

if [[ ! -f "$BIN" ]]; then
  echo "codesign-spyder: missing $BIN — run make build first" >&2
  exit 1
fi

# A hardened binary signed with our Team ID cannot load a dylib signed by
# anyone else: dyld kills it at launch ("different Team IDs"). v0.116.0
# shipped that way. Refuse to sign anything linking Homebrew or
# /usr/local libraries; link them statically (scripts/sodium-pkgconfig.sh).
foreign=$(otool -L "$BIN" 2>/dev/null | awk 'NR > 1 && ($1 ~ "^/opt/homebrew/" || $1 ~ "^/usr/local/") { print $1 }')
if [[ -n "$foreign" ]]; then
  echo "codesign-spyder: $BIN links libraries it could not load once signed:" >&2
  printf '  %s\n' $foreign >&2
  echo 'codesign-spyder: build with PKG_CONFIG_PATH="$(scripts/sodium-pkgconfig.sh)" (make build does)' >&2
  exit 1
fi

cert_ou() {
  security find-certificate -c "$1" -p 2>/dev/null |
    openssl x509 -noout -subject 2>/dev/null |
    sed -n 's#.*OU *= *\([^,/]*\).*#\1#p'
}

pick_identity_for_team() {
  local team=$1 kind=$2 name ou id_list
  id_list=$(mktemp)
  trap 'rm -f "$id_list"' RETURN
  security find-identity -v -p codesigning 2>/dev/null |
    sed -n 's/^[[:space:]]*[0-9]*) [0-9A-F]* "\(.*\)"/\1/p' >"$id_list"
  while IFS= read -r name; do
    [[ "$name" == *"$kind"* ]] || continue
    ou=$(cert_ou "$name")
    [[ "$ou" == "$team" ]] || continue
    printf '%s\n' "$name"
    return 0
  done <"$id_list"
  return 1
}

pick_identity() {
  if [[ -n "${SPYDER_CODESIGN_IDENTITY:-}" ]]; then
    printf '%s\n' "$SPYDER_CODESIGN_IDENTITY"
    return
  fi
  local id
  id=$(pick_identity_for_team "$TEAM_ID" "Developer ID Application" || true)
  if [[ -n "$id" ]]; then
    printf '%s\n' "$id"
    return
  fi
  id=$(pick_identity_for_team "$TEAM_ID" "Apple Development" || true)
  if [[ -n "$id" ]]; then
    printf '%s\n' "$id"
    return
  fi
  echo "codesign-spyder: no Developer ID Application or Apple Development identity for team ${TEAM_ID}" >&2
  echo "  import a Canticode Pty Ltd (${TEAM_ID}) cert into the login keychain, or set SPYDER_CODESIGN_IDENTITY" >&2
  exit 1
}

IDENTITY="$(pick_identity)"
TIMESTAMP_OPT="--timestamp"
if [[ "$IDENTITY" == *"Apple Development"* ]]; then
  TIMESTAMP_OPT="--timestamp=none"
fi

if [[ "${SPYDER_SIGNING_STAGE:-}" == "1" ]]; then
  echo "codesign-spyder: signing $BIN"
  echo "  team:       ${TEAM_ID}"
  echo "  identity:   $IDENTITY"
  echo "  identifier: $BUNDLE_ID"
  echo "  timestamp:  $TIMESTAMP_OPT"
  codesign --force --sign "$IDENTITY" \
    --identifier "$BUNDLE_ID" \
    --options runtime \
    "$TIMESTAMP_OPT" \
    "$BIN"
  exit 0
fi

# Publish by rename. atomic-install chmods 0755 after this returns;
# signing the mktemp copy used to leave the binary mode 0600.
export SPYDER_SIGN_ID="$BUNDLE_ID"
export SPYDER_SIGNING_STAGE=1
exec "$(CDPATH='' cd "$(dirname "$0")" && pwd)/atomic-install.sh" "$BIN" "$BIN" --sign "$0"
