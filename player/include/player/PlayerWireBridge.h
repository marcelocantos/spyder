// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// PlayerWireBridge — the wire half of the player (brokered modality).
//
// Counterpart to ServerWireBridge on the server side. Owns the player's
// WebSocket to the stream relay (spyder), the H.264 decoder, and the AVCC parameter-set parser.
// Handles the SessionConfig → DeviceInfo handshake, buffers the latest
// decoded frame for the render subsystem to consume, and sends input
// events upstream to the server.
//
// Deliberately agnostic of SDL windowing / rendering — the player render
// subsystem (PlayerRender) owns all SDL state.
#pragma once

#include <player/Linalg.h>

#include <wire/Protocol.h>
#include <player/VideoDecoder.h>

#include <SDL3/SDL_events.h>
#include <player/CmdStream.h>

#include <cstddef>
#include <cstdint>
#include <memory>
#include <string>
#include <vector>

namespace spyder {

namespace perf { class PerfMeter; }

class WsConnection;

class PlayerWireBridge {
public:
    struct Config {
        std::string host;
        int port = 3030;
        std::string serverName = "server";
        int connectTimeoutMs = 2000;
        // 🎯T93.3: an already-open connection carrying the stream wire (a
        // pigeon `wire/<server>` stream). When set, connect() uses it instead
        // of dialling the relay's /ws/wire WebSocket.
        std::shared_ptr<WsConnection> connection;
    };

    // A decoded video frame ready for display. Owns its plane data so it
    // remains valid after the decoder callback returns. Plane count and
    // stride layout depend on `format` — see player/VideoDecoder.h's VideoFrame
    // for the contract; DecodedFrame is the owned counterpart.
    struct DecodedFrame {
        VideoFrame::Format format = VideoFrame::Format::BGRA;
        int width = 0;
        int height = 0;
        std::vector<uint8_t> plane0;
        std::vector<uint8_t> plane1;
        std::vector<uint8_t> plane2;
        int stride0 = 0;
        int stride1 = 0;
        int stride2 = 0;
        // SP2V seq and the SP2F serverUs of the access unit this frame was
        // decoded from (serverUs 0 when no metadata matched). Matched in
        // decode order: H.264 here has no frame reordering.
        uint32_t seq = 0;
        uint64_t serverUs = 0;

        // View this owned frame as a VideoFrame with raw plane pointers.
        // Pointers are valid until the next mutation of *this.
        VideoFrame view() const {
            VideoFrame f;
            f.format = format;
            f.width = width;
            f.height = height;
            f.planes[0] = plane0.empty() ? nullptr : plane0.data();
            f.planes[1] = plane1.empty() ? nullptr : plane1.data();
            f.planes[2] = plane2.empty() ? nullptr : plane2.data();
            f.strides[0] = stride0;
            f.strides[1] = stride1;
            f.strides[2] = stride2;
            return f;
        }
    };

    explicit PlayerWireBridge(Config);
    ~PlayerWireBridge();

    PlayerWireBridge(const PlayerWireBridge&) = delete;
    PlayerWireBridge& operator=(const PlayerWireBridge&) = delete;

    // Connect to the stream relay (spyder) and wait for SessionConfig. Blocks until received
    // or connection fails. Fills `outConfig` on success.
    bool connect(wire::SessionConfig& outConfig);

    // Send DeviceInfo upstream. Call after connect() and after the
    // render subsystem has decided window dimensions.
    bool sendDeviceInfo(const wire::DeviceInfo&);

    // 🎯T128.9.1: Send versioned PlayerCapabilities (SP2K) immediately after
    // DeviceInfo (transports, sokol backend, shader formats, texture formats).
    // 🎯T204.9: also ORs in the codec's streamFeatures and, once per
    // connection, follows SP2K with the durable blob store's SP2H inventory.
    bool sendPlayerCapabilities(const wire::PlayerCapabilities&);

    // 🎯T204.9: send SP2R for BlobRefs the cache could not resolve (called
    // from pump(); public for tests and callers that replay off-pump).
    void sendBlobResendRequests();

    // Mid-session SessionConfig from the server (transport change, or a
    // seat-promotion re-handshake — 🎯T156.3). The player answers a
    // SessionConfig with DeviceInfo, mid-session exactly as at connect;
    // the callback runs on the pump thread.
    void setOnSessionConfigUpdate(std::function<void(const wire::SessionConfig&)>);

    // ge 🎯T218: SP2O game audio payloads (after the MessageHeader), on the
    // pump thread. Setting a handler before sendPlayerCapabilities advertises
    // wire::kStreamFeatAudio, so the server streams the game's audio.
    void setOnAudioPacket(std::function<void(const std::uint8_t*, std::size_t)>);

    // 🎯T219.1 Player → server: SP2Q gyroscope / attitude sample. The
    // caller sends only when SessionConfig asked and the player advertised
    // kStreamFeatMotion (MotionStreamer).
    bool sendMotionSample(const wire::MotionSample&);

    // Player → server: safe-area change (orientation / chrome).
    bool sendSafeAreaUpdate(const wire::SafeAreaUpdate&);

    // Player → server: viewer lifecycle (background, back, memory, audio).
    bool sendLifecycle(const wire::ViewerLifecycle&);

    // 🎯T154 SP2T: player → server full sqlite serialize of durable main.
    bool sendSp2tSnapshot(const std::vector<uint8_t>& sqliteDump);

    // 🎯T154 SP2T: server → player durable push (poll after pump).
    bool pollSp2tSnapshot(std::vector<uint8_t>& outDump);

    // Send an SDL event (coordinate-mapped by caller) to the server.
    void sendEvent(const SDL_Event&);

    // Drain available wire messages, decoding any H.264 frames into the
    // internal frame buffer. Returns false if the connection has closed.
    bool pump();

    // If a new decoded frame is available since the last call, move it
    // into `out` and return true. Returns false if no new frame.
    bool pollFrame(DecodedFrame& out);

    // 🎯T128 command-stream display frame (sprite runs). Prefer over pollFrame
    // when transport is cmdstream — no multi-MB Present path.
    struct CmdImage {
        uint32_t id = 0;
        uint16_t w = 0, h = 0;
        std::vector<uint8_t> rgba; // RGBA8 premul
    };
    struct CmdSpriteRun {
        uint32_t imageId = 0;
        uint16_t nVerts = 0;
        std::vector<uint8_t> verts; // nVerts * 24 bytes
        float mvp[16]{};
    };
    struct CmdDisplayFrame {
        uint32_t seq = 0;
        size_t wireBytes = 0;
        // 🎯T159: server emit time (unix epoch µs) from the SP2F metadata
        // that preceded this frame; 0 when the server predates v9.
        uint64_t serverUs = 0;
        // Server swapchain size (pixels) — player letterboxes to this aspect.
        uint16_t contentW = 0;
        uint16_t contentH = 0;
        std::vector<CmdImage> images; // MakeImage this frame (may be empty when warm)
        std::vector<CmdSpriteRun> runs;
        bool hasPresent = false; // legacy Present path still fills pollFrame
    };
    bool pollCmdFrame(CmdDisplayFrame& out);

    // 🎯T256 full sokol command-stream packets (Op::Sg* >= 50). Preserved in
    // exact arrival order so no Blob / SgMake* / SgDestroy* / SgUpdate* is
    // ever dropped.
    struct SokolPacket {
        uint32_t seq = 0;
        uint64_t serverUs = 0;
        uint64_t arrivalSteadyUs = 0;  // 🎯T220 off the wire (steady clock)
        uint64_t arrivalEpochUs = 0;   // the same, epoch µs (ge 🎯T218 hold)
        // BlobRefs that were not in memory on arrival; their store loads run
        // on a worker (cmdstream::Cache::prefetch). Replay waits for them.
        std::vector<cmdstream::Hash> blobRefs;
        std::vector<uint8_t> payload;
    };
    bool pollSokolPackets(std::vector<SokolPacket>& out);
    cmdstream::Cache* cmdCache();

    // 🎯T158: server-owned arm state (SP2A). Returns -1 when no new state
    // arrived since the last poll; else 0/1. The glass applies this to
    // relative-mouse delivery only — no tilt semantics.
    int pollArmState();

    // 🎯T220 stream performance attribution. The bridge feeds arrivals and
    // SP2Z server reports into `meter` (main thread; may be null), advertises
    // kStreamFeatPerfReport, and sendPerfPing() sends an SP2z clock probe —
    // a no-op until the server has proven it speaks SP2Z.
    void setPerfMeter(perf::PerfMeter* meter);
    // ge 🎯T224: the ping (SP2z v2) also carries this glass's display
    // refresh (mHz, 0 = unknown) and the meter's pacing counts since the
    // previous ping, which the server paces its frame rate to.
    void sendPerfPing(uint32_t displayMilliHz);

    // 🎯T219.2/.5 SP2U glass-effect payloads (MessageHeader stripped)
    // received since the last poll, in arrival order. Performed by
    // glassfx::service (player/src/GlassEffects.cpp).
    bool pollGlassEffects(std::vector<std::vector<uint8_t>>& out);
    // 🎯T219.5 SP2u reply payload (e.g. clipboard text) to the server.
    bool sendGlassEffectReply(const std::vector<uint8_t>& payload);

    // 🎯T219.3 SP2J: the game's latest text-input state, if a new one
    // arrived since the last poll. The caller applies it to its window
    // (main thread — SDL video). See src/TextInput.h.
    bool pollTextInputControl(wire::TextInputControl& out);

    // 🎯T219.3 SP2j: one committed (wire::kTextEventCommit) or composition
    // (wire::kTextEventEditing) text event. Sent only once the server has
    // started text input over SP2J this connection — a server that never
    // sent SP2J does not understand SP2j.
    void sendTextEvent(uint8_t kind, const std::string& text, int32_t start, int32_t length);

    // 🎯T219.4 SP2P purchase requests (raw payloads, oldest first) and the
    // SP2p answer. Handled by PlayerIap.
    bool pollIapRequests(std::vector<std::vector<uint8_t>>& out);
    bool sendIapResult(const std::vector<uint8_t>& payload);

    // Extra PlayerCapabilities.streamFeatures bits this glass's own
    // subsystems support (OR-ed into every SP2K send). The one place a
    // platform-dependent feature is declared (motion sensors, the IAP
    // sheet); bits for messages the bridge itself handles (blobs, perf,
    // glass effects, text input, audio) are added by sendPlayerCapabilities.
    void addStreamFeatures(uint32_t bits);

    // Stats for the frame log in the main loop.
    struct PumpStats {
        int framesThisTick = 0;
        uint32_t lastSeq = 0;
        size_t lastWireBytes = 0;
        bool cmdstream = false;
    };
    PumpStats lastPumpStats() const;

    bool isOpen() const;
    void close();

private:
    struct Impl;
    std::unique_ptr<Impl> i_;
};

} // namespace spyder
