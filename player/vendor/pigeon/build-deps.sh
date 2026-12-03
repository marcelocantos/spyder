#!/usr/bin/env bash
# Copyright 2026 Marcelo Cantos
# SPDX-License-Identifier: Apache-2.0
#
# Build pigeon's native dependencies (libsodium, quictls, ngtcp2) for the
# player (🎯T93.3). The sources are submodules under
# player/vendor/github.com/ at the SHAs pigeon pins; the pigeon C core
# itself (src/, include/) is compiled by each platform's own build.
#
#   player/vendor/pigeon/build-deps.sh macos|iphoneos|iphonesimulator|android-arm64
#
# Output: player/vendor/pigeon/build/<target>/{lib,include} (not committed).
# A stamp records the submodule SHAs; a rebuild happens only when they change.
# Adapted from pigeon's c/vendor/build{,-ios,-android}.sh.

set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
VENDOR="$(cd "$HERE/.." && pwd)"
SODIUM_SRC="$VENDOR/github.com/jedisct1/libsodium"
OPENSSL_SRC="$VENDOR/github.com/quictls/openssl"
NGTCP2_SRC="$VENDOR/github.com/ngtcp2/ngtcp2"
JOBS="$(sysctl -n hw.logicalcpu 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)"
IOS_MIN="${IOS_DEPLOYMENT_TARGET:-16.0}"
MACOS_MIN="${MACOSX_DEPLOYMENT_TARGET:-13.0}"
# The player's Android minSdk; archives built for a higher API could reference
# libc symbols an older device lacks.
NDK_API="${ANDROID_NDK_API:-26}"

TARGET="${1:-}"
case "$TARGET" in
    macos|iphoneos|iphonesimulator|android-arm64) ;;
    *) echo "usage: $0 macos|iphoneos|iphonesimulator|android-arm64" >&2; exit 2 ;;
esac

if [ ! -f "$SODIUM_SRC/autogen.sh" ] || [ ! -f "$OPENSSL_SRC/Configure" ] || [ ! -f "$NGTCP2_SRC/CMakeLists.txt" ]; then
    git -C "$VENDOR" submodule update --init \
        github.com/jedisct1/libsodium github.com/quictls/openssl github.com/ngtcp2/ngtcp2
fi

OUT="$HERE/build/$TARGET"
WORK="$HERE/build/work-$TARGET"
stamp_want="$(for s in "$SODIUM_SRC" "$OPENSSL_SRC" "$NGTCP2_SRC"; do git -C "$s" rev-parse HEAD; done; echo "api=$NDK_API ios=$IOS_MIN macos=$MACOS_MIN")"
if [ -f "$OUT/.stamp" ] && [ "$(cat "$OUT/.stamp")" = "$stamp_want" ]; then
    exit 0
fi

rm -rf "$OUT" "$WORK"
mkdir -p "$OUT/lib" "$OUT/include" "$WORK"

# Builds run on a copy of each tree so the submodules stay clean and
# targets do not share generated configuration.
export_source() {
    mkdir -p "$2"
    git -C "$1" archive --format=tar HEAD | tar -x -C "$2"
}

ngtcp2_cmake() {
    cmake -S "$NGTCP2_SRC" -B "$WORK/ngtcp2" "$@" \
        -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX="$OUT" \
        -DENABLE_SHARED_LIB=OFF -DENABLE_STATIC_LIB=ON \
        -DENABLE_OPENSSL=ON -DOPENSSL_ROOT_DIR="$OUT" \
        -DOPENSSL_INCLUDE_DIR="$OUT/include" \
        -DOPENSSL_SSL_LIBRARY="$OUT/lib/libssl.a" \
        -DOPENSSL_CRYPTO_LIBRARY="$OUT/lib/libcrypto.a" \
        -DENABLE_LIB_ONLY=ON -DENABLE_GNUTLS=OFF \
        -DENABLE_BORINGSSL=OFF -DENABLE_WOLFSSL=OFF \
        -DENABLE_PICOTLS=OFF -DBUILD_TESTING=OFF
    cmake --build "$WORK/ngtcp2" --parallel "$JOBS"
    cmake --install "$WORK/ngtcp2"
}

export_source "$SODIUM_SRC" "$WORK/libsodium"
export_source "$OPENSSL_SRC" "$WORK/quictls"

case "$TARGET" in
macos)
    (
        cd "$WORK/libsodium"
        ./autogen.sh -s
        MACOSX_DEPLOYMENT_TARGET="$MACOS_MIN" ./configure --prefix="$OUT" \
            --disable-shared --enable-static --disable-debug-checks --with-pic
        MACOSX_DEPLOYMENT_TARGET="$MACOS_MIN" make -j"$JOBS"
        make install
    )
    (
        cd "$WORK/quictls"
        MACOSX_DEPLOYMENT_TARGET="$MACOS_MIN" ./Configure darwin64-arm64-cc \
            --prefix="$OUT" --openssldir="$OUT/etc/ssl" \
            no-shared no-tests enable-quic -fPIC "-mmacosx-version-min=$MACOS_MIN"
        make -j"$JOBS" build_libs
        make install_dev
    )
    ngtcp2_cmake -DCMAKE_OSX_ARCHITECTURES=arm64 -DCMAKE_OSX_DEPLOYMENT_TARGET="$MACOS_MIN"
    ;;
iphoneos|iphonesimulator)
    if [ "$TARGET" = iphoneos ]; then
        triple="arm64-apple-ios$IOS_MIN"; ossl_target=ios64-xcrun; ossl_flag="-mios-version-min=$IOS_MIN"
    else
        triple="arm64-apple-ios$IOS_MIN-simulator"; ossl_target=iossimulator-arm64-xcrun; ossl_flag="-mios-simulator-version-min=$IOS_MIN"
    fi
    sysroot="$(xcrun --sdk "$TARGET" --show-sdk-path)"
    cc="$(xcrun --sdk "$TARGET" --find clang)"
    cflags="-target $triple -isysroot $sysroot -Os -fPIC -fno-common"
    (
        cd "$WORK/libsodium"
        ./autogen.sh -s
        CC="$cc" CFLAGS="$cflags" LDFLAGS="-target $triple -isysroot $sysroot" \
            ./configure --host=aarch64-apple-darwin --prefix="$OUT" \
            --disable-shared --enable-static --disable-debug-checks --with-pic
        make -j"$JOBS"
        make install
    )
    (
        cd "$WORK/quictls"
        ./Configure --config="$HERE/quictls-ios.conf" "$ossl_target" \
            --prefix="$OUT" --openssldir="$OUT/etc/ssl" \
            no-shared no-tests enable-quic "$ossl_flag" -fPIC
        make -j"$JOBS" build_libs
        make install_dev
    )
    ngtcp2_cmake -DCMAKE_SYSTEM_NAME=iOS -DCMAKE_OSX_SYSROOT="$TARGET" \
        -DCMAKE_OSX_ARCHITECTURES=arm64 -DCMAKE_OSX_DEPLOYMENT_TARGET="$IOS_MIN"
    ;;
android-arm64)
    NDK="${ANDROID_NDK_HOME:-${ANDROID_NDK_ROOT:-}}"
    if [ -z "$NDK" ]; then
        sdk_root="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-$HOME/Library/Android/sdk}}"
        # The player's gradle ndkVersion; keep in sync with android/app/build.gradle.
        NDK="$sdk_root/ndk/27.0.12077973"
    fi
    bin="$NDK/toolchains/llvm/prebuilt/$(uname | tr '[:upper:]' '[:lower:]')-x86_64/bin"
    sysroot="$(dirname "$bin")/sysroot"
    if [ ! -x "$bin/aarch64-linux-android${NDK_API}-clang" ]; then
        echo "error: NDK clang for API $NDK_API not found under $bin" >&2
        exit 1
    fi
    (
        cd "$WORK/libsodium"
        ./autogen.sh -s
        CC="$bin/aarch64-linux-android${NDK_API}-clang" AR="$bin/llvm-ar" RANLIB="$bin/llvm-ranlib" \
            STRIP="$bin/llvm-strip" CFLAGS="-Os -march=armv8-a+crypto -fPIC" \
            LDFLAGS="-Wl,-z,max-page-size=16384" \
            ./configure --host=aarch64-linux-android --prefix="$OUT" \
            --disable-shared --enable-static --disable-pie --disable-soname-versions \
            --with-sysroot="$sysroot"
        make -j"$JOBS"
        make install
    )
    (
        cd "$WORK/quictls"
        PATH="$bin:$PATH" ANDROID_NDK_ROOT="$NDK" ANDROID_NDK_HOME="$NDK" \
            ./Configure android-arm64 -D__ANDROID_API__="$NDK_API" \
            --prefix="$OUT" --openssldir="$OUT/etc/ssl" \
            no-shared no-tests enable-quic -fPIC
        PATH="$bin:$PATH" make -j"$JOBS" build_libs
        make install_dev
    )
    ngtcp2_cmake -DCMAKE_TOOLCHAIN_FILE="$NDK/build/cmake/android.toolchain.cmake" \
        -DANDROID_ABI=arm64-v8a -DANDROID_PLATFORM="android-$NDK_API"
    ;;
esac

for lib in libsodium libssl libcrypto libngtcp2 libngtcp2_crypto_quictls; do
    if [ ! -s "$OUT/lib/$lib.a" ]; then
        echo "error: missing $TARGET archive $OUT/lib/$lib.a" >&2
        exit 1
    fi
done
rm -rf "$WORK" "$OUT/lib/pkgconfig" "$OUT/lib/cmake" "$OUT/share" "$OUT/etc"
echo "$stamp_want" > "$OUT/.stamp"
echo "==> pigeon deps for $TARGET ready in $OUT"
