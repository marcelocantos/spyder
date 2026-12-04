// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Compile-time / runtime oracle for the stream wire layout the spyder
// player speaks. Ge's server encoder must match these sizes and magics
// (protocol-only coupling). Run via `make -C player check-wire`.

#include <wire/Protocol.h>

#include <cstddef>
#include <cstdio>
#include <cstdlib>
#include <type_traits>

#define CHECK(cond)                                                            \
    do {                                                                       \
        if (!(cond)) {                                                         \
            std::fprintf(stderr, "check-wire-layout FAIL: %s (%s:%d)\n", #cond,  \
                         __FILE__, __LINE__);                                  \
            std::exit(1);                                                      \
        }                                                                      \
    } while (0)

int main() {
    using namespace wire;

    // Magics — must match the game server's wire encoder (SP2* on the wire).
    CHECK(kVideoStreamMagic == 0x53503256u); // "SP2V"
    CHECK(kSdlEventMagic == 0x53503249u);    // "SP2I"
    CHECK(kSessionConfigMagic != 0);
    CHECK(kDeviceInfoMagic != 0);
    CHECK(kCapH264 == 8u);  // v7+ capability ladder (🎯T101.5)

    // Struct sizes — drift here means silent wire breakage.
    CHECK(sizeof(MessageHeader) == 8);
    CHECK(sizeof(SessionConfig) >= 8);
    CHECK(sizeof(DeviceInfo) >= 16);
    CHECK(std::is_trivially_copyable_v<MessageHeader>);
    CHECK(std::is_trivially_copyable_v<SessionConfig>);
    CHECK(std::is_trivially_copyable_v<DeviceInfo>);
    // v9 (🎯T158/T159): fixed layouts — these are byte-copied on the wire.
    CHECK(sizeof(ArmState) == 8);
    CHECK(sizeof(FrameMeta) == 16);
    CHECK(std::is_trivially_copyable_v<ArmState>);
    CHECK(std::is_trivially_copyable_v<FrameMeta>);
    // v10 (🎯T128.9.1): PlayerCapabilities (SP2K)
    CHECK(kPlayerCapsMagic == 0x5350324Bu);
    CHECK(std::is_trivially_copyable_v<PlayerCapabilities>);
    // v11 (🎯T204.9): caps v2 streamFeatures, SP2H inventory, SP2R resend.
    CHECK(kProtocolVersion == 11);
    CHECK(kPlayerCapsVersion == 2);
    CHECK(sizeof(PlayerCapabilities) == 24);
    CHECK(offsetof(PlayerCapabilities, streamFeatures) == 20);
    CHECK(kStreamFeatCompressedBlobs == 1u);
    CHECK(kStreamFeatBlobInventory == 2u);
    CHECK(kStreamFeatBlobResend == 4u);
    // v12 pending (🎯T219.2/.5): SP2U glass effects + SP2u replies.
    CHECK(kStreamFeatGlassEffects == (1u << 5));
    CHECK(kGlassEffectMagic == 0x53503255u);       // "SP2U"
    CHECK(kGlassEffectReplyMagic == 0x53503275u);  // "SP2u"
    CHECK(sizeof(GlassEffect) == 24);
    CHECK(sizeof(GlassEffectReply) == 20);
    CHECK(offsetof(GlassEffect, requestId) == 12);
    CHECK(offsetof(GlassEffect, textLen) == 16);
    CHECK(offsetof(GlassEffectReply, textLen) == 16);
    CHECK(std::is_trivially_copyable_v<GlassEffect>);
    CHECK(std::is_trivially_copyable_v<GlassEffectReply>);
    CHECK(kBlobInventoryMagic == 0x53503248u);  // "SP2H"
    CHECK(kBlobResendMagic == 0x53503252u);     // "SP2R"
    CHECK(sizeof(BlobInventoryHeader) == 12);
    CHECK(offsetof(BlobInventoryHeader, count) == 8);
    CHECK(sizeof(BlobResendHeader) == 12);
    CHECK(offsetof(BlobResendHeader, count) == 8);
    CHECK(kBlobInventoryFinal == 1u);
    CHECK(kMaxInventoryHashesPerMessage == 65536u);
    CHECK(kMaxResendHashesPerMessage == 4096u);

    std::printf("check-wire-layout OK "
                "(MessageHeader=%zu SessionConfig=%zu DeviceInfo=%zu)\n",
                sizeof(MessageHeader), sizeof(SessionConfig), sizeof(DeviceInfo));
    return 0;
}
