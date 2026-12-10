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
    CHECK(kProtocolVersion == 12);
    CHECK(kPlayerCapsVersion == 2);
    CHECK(sizeof(PlayerCapabilities) == 24);
    CHECK(offsetof(PlayerCapabilities, streamFeatures) == 20);
    CHECK(kStreamFeatCompressedBlobs == 1u);
    CHECK(kStreamFeatBlobInventory == 2u);
    CHECK(kStreamFeatBlobResend == 4u);
    // v12: bits 0..8 are all assigned, each to one feature.
    CHECK((kStreamFeatCompressedBlobs | kStreamFeatBlobInventory | kStreamFeatBlobResend |
           kStreamFeatAudio | kStreamFeatMotion | kStreamFeatGlassEffects |
           kStreamFeatTextInput | kStreamFeatIap | kStreamFeatPerfReport) == 0x1FFu);
    // v12 (ge 🎯T219.2/.5): SP2U glass effects + SP2u replies.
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
    // 🎯T219.4 in-app purchase on the glass.
    CHECK(kStreamFeatIap == (1u << 7));
    CHECK(kIapRequestMagic == 0x53503250u);     // "SP2P"
    CHECK(kIapResultMagic == 0x53503270u);      // "SP2p"
    CHECK(sizeof(IapRequest) == 20);
    CHECK(offsetof(IapRequest, requestId) == 8);
    CHECK(offsetof(IapRequest, headerBytes) == 18);
    CHECK(sizeof(IapResult) == 20);
    CHECK(offsetof(IapResult, requestId) == 8);
    CHECK(offsetof(IapResult, headerBytes) == 16);
    CHECK(kBlobInventoryFinal == 1u);
    CHECK(kMaxInventoryHashesPerMessage == 65536u);
    CHECK(kMaxResendHashesPerMessage == 4096u);
    // v12 (ge 🎯T220): SP2Z perf report, SP2z ping, feature bit 8.
    CHECK(kPerfReportMagic == 0x5350325Au);  // "SP2Z"
    CHECK(kPerfPingMagic == 0x5350327Au);    // "SP2z"
    CHECK(kStreamFeatPerfReport == (1u << 8));
    CHECK(sizeof(PerfReport) == 72);
    CHECK(offsetof(PerfReport, echoPlayerUs) == 8);
    CHECK(offsetof(PerfReport, windowUs) == 32);
    CHECK(offsetof(PerfReport, throttleUs) == 68);
    CHECK(sizeof(PerfPing) == 32);  // v2 (ge 🎯T224); v1 is its first 16 bytes
    CHECK(offsetof(PerfPing, playerUs) == 8);
    CHECK(offsetof(PerfPing, displayMilliHz) == 16);
    CHECK(offsetof(PerfPing, paceWindowUs) == 20);
    CHECK(offsetof(PerfPing, presented) == 24);
    CHECK(offsetof(PerfPing, shed) == 26);
    CHECK(offsetof(PerfPing, arrived) == 28);
    CHECK(std::is_trivially_copyable_v<PerfReport>);
    CHECK(std::is_trivially_copyable_v<PerfPing>);
    // v12 (ge 🎯T218): SP2O game audio.
    CHECK(kAudioMagic == 0x5350324Fu);  // "SP2O"
    CHECK(kStreamFeatAudio == 8u);
    CHECK(sizeof(AudioPacketHeader) == 40);
    CHECK(offsetof(AudioPacketHeader, headerBytes) == 6);
    CHECK(offsetof(AudioPacketHeader, kind) == 8);
    CHECK(offsetof(AudioPacketHeader, seq) == 12);
    CHECK(offsetof(AudioPacketHeader, samplePos) == 16);
    CHECK(offsetof(AudioPacketHeader, serverUs) == 24);
    CHECK(offsetof(AudioPacketHeader, frameSeq) == 32);
    CHECK(offsetof(AudioPacketHeader, payloadBytes) == 36);
    CHECK(sizeof(AudioStreamConfig) == 12);
    CHECK(std::is_trivially_copyable_v<AudioPacketHeader>);
    CHECK(std::is_trivially_copyable_v<AudioStreamConfig>);
    // v12 (ge 🎯T219.1): SP2Q motion samples, SessionConfig.motionHz.
    CHECK(kMotionSampleMagic == 0x53503251u);  // "SP2Q"
    CHECK(sizeof(MotionSample) == 48);
    CHECK(std::is_trivially_copyable_v<MotionSample>);
    CHECK(kStreamFeatMotion == 16u);
    CHECK(sizeof(SessionConfig) == 12);
    CHECK(offsetof(SessionConfig, motionHz) == 8);
    CHECK(kSessionConfigMinBytes == 8);
    // v12 (ge 🎯T219.3): SP2J text-input control, SP2j text events.
    CHECK(kStreamFeatTextInput == (1u << 6));
    CHECK(kTextInputControlMagic == 0x5350324Au);  // "SP2J"
    CHECK(kTextInputEventMagic == 0x5350326Au);    // "SP2j"
    CHECK(sizeof(TextInputControl) == 32);
    CHECK(offsetof(TextInputControl, flags) == 6);
    CHECK(offsetof(TextInputControl, areaX) == 12);
    CHECK(offsetof(TextInputControl, cursor) == 28);
    CHECK(sizeof(TextInputEventHeader) == 20);
    CHECK(offsetof(TextInputEventHeader, headerBytes) == 6);
    CHECK(offsetof(TextInputEventHeader, kind) == 8);
    CHECK(offsetof(TextInputEventHeader, start) == 12);
    CHECK(std::is_trivially_copyable_v<TextInputControl>);
    CHECK(std::is_trivially_copyable_v<TextInputEventHeader>);

    std::printf("check-wire-layout OK "
                "(MessageHeader=%zu SessionConfig=%zu DeviceInfo=%zu)\n",
                sizeof(MessageHeader), sizeof(SessionConfig), sizeof(DeviceInfo));
    return 0;
}
