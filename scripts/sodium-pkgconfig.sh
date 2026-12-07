#!/usr/bin/env bash
# Copyright 2026 Marcelo Cantos
# SPDX-License-Identifier: Apache-2.0
#
# Print a PKG_CONFIG_PATH directory whose libsodium.pc links the vendored,
# static macOS libsodium (player/vendor/pigeon/build/macos), building it
# first if it is missing.
#
# pigeon's cgo package (cwire) asks pkg-config for libsodium. Left alone,
# that finds Homebrew's dylib, and a hardened-runtime spyder signed with
# our Team ID cannot load it ("different Team IDs"): v0.116.0 shipped that
# way and would not start. Never link Homebrew C libraries.
#
#   PKG_CONFIG_PATH="$(scripts/sodium-pkgconfig.sh)" go build ...
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
prefix="$root/player/vendor/pigeon/build/macos"
if [[ ! -f "$prefix/lib/libsodium.a" || ! -f "$prefix/include/sodium.h" ]]; then
	echo "sodium-pkgconfig: building vendored libsodium for macOS" >&2
	"$root/player/vendor/pigeon/build-deps.sh" macos >&2
fi

dir="$root/build/pkgconfig"
mkdir -p "$dir"
version="$(sed -n 's/^#define SODIUM_VERSION_STRING "\(.*\)"/\1/p' "$prefix/include/sodium/version.h" 2>/dev/null || true)"
cat >"$dir/libsodium.pc" <<EOF
prefix=$prefix
Name: libsodium
Description: vendored static libsodium for spyder (scripts/sodium-pkgconfig.sh)
Version: ${version:-vendored}
Cflags: -I\${prefix}/include
Libs: \${prefix}/lib/libsodium.a
EOF
echo "$dir"
