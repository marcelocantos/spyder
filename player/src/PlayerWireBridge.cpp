// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include <player/PlayerWireBridge.h>
#include <player/BlobStore.h>
#include <player/CmdStream.h>
#include <player/PerfMeter.h>
#include <player/VideoDecoder.h>
#include <player/WebSocketClient.h>
#include <player/svg.h>   // rasterizeSvgToPixels (CPU; no GPU on player)
#include <player/text.h>  // rasterizeTextToPixelsFromMemory

#include "wire_input.h"
#include "TextInput.h"

#include <SDL3/SDL_iostream.h>
#include <SDL3/SDL_surface.h>
#include <SDL3_image/SDL_image.h>
#include <lz4.h>
#include <spdlog/spdlog.h>

#include <algorithm>
#include <chrono>
#include <cstring>
#include <deque>
#include <mutex>
#include <string>
#include <string_view>
#include <unordered_map>
#include <utility>
#include <vector>

namespace spyder {

namespace {

// Parse AVCC-format NAL units from encoded frame data.
// AVCC format: [4-byte big-endian length][NAL body] repeated.
// For keyframes the encoder prepends SPS and PPS NAL units.
// NAL type is (first byte of NAL body) & 0x1F:
//   7 = SPS, 8 = PPS, 5 = IDR (keyframe), 1 = non-IDR (P-frame)
struct AVCCParser {
    std::vector<uint8_t> sps, pps;
    bool paramsDirty = false;

    std::vector<std::pair<const uint8_t*, size_t>>
    parse(const uint8_t* data, size_t size) {
        std::vector<std::pair<const uint8_t*, size_t>> frameNals;
        size_t offset = 0;
        while (offset + 4 <= size) {
            uint32_t nalLen = (uint32_t(data[offset]) << 24)
                            | (uint32_t(data[offset+1]) << 16)
                            | (uint32_t(data[offset+2]) << 8)
                            | uint32_t(data[offset+3]);
            offset += 4;
            if (nalLen == 0 || offset + nalLen > size) break;

            const uint8_t* nalBody = data + offset;
            uint8_t nalType = nalBody[0] & 0x1F;

            if (nalType == 7) {
                if (sps.size() != nalLen || std::memcmp(sps.data(), nalBody, nalLen) != 0) {
                    sps.assign(nalBody, nalBody + nalLen);
                    paramsDirty = true;
                }
            } else if (nalType == 8) {
                if (pps.size() != nalLen || std::memcmp(pps.data(), nalBody, nalLen) != 0) {
                    pps.assign(nalBody, nalBody + nalLen);
                    paramsDirty = true;
                }
            } else {
                frameNals.emplace_back(nalBody, nalLen);
            }
            offset += nalLen;
        }
        return frameNals;
    }

    bool hasParams() const { return !sps.empty() && !pps.empty(); }
};

// 🎯T220 when the message recvBinary just returned arrived: the transport's
// reader-thread stamp (pigeon) or now (read straight off the socket).
void perfArrival(const WsConnection& conn, uint64_t& steadyUs, uint64_t& unixUs) {
    using namespace std::chrono;
    const uint64_t nowSteady = static_cast<uint64_t>(
        duration_cast<microseconds>(steady_clock::now().time_since_epoch()).count());
    const uint64_t nowUnix = static_cast<uint64_t>(
        duration_cast<microseconds>(system_clock::now().time_since_epoch()).count());
    const uint64_t stamped = conn.lastRecvSteadyUs();
    steadyUs = (stamped != 0 && stamped <= nowSteady) ? stamped : nowSteady;
    unixUs = nowUnix - (nowSteady - steadyUs);
}

// Access units the decoder may hold before its output (MediaCodec and
// VideoToolbox hold one or two at low latency).
constexpr size_t kMaxDecodeInFlight = 8;

} // namespace

struct PlayerWireBridge::Impl {
    Config cfg;
    std::shared_ptr<WsConnection> conn;
    std::unique_ptr<VideoDecoder> decoder;
    AVCCParser avcc;

    // Frame buffer, written from decoder callback (VT thread), read from pump.
    std::mutex frameMutex;
    DecodedFrame pending;
    bool pendingReady = false;
    // Access units submitted to the decoder and not yet output: {seq,
    // serverUs}, oldest first (frameMutex). Bounded, so a decoder that
    // drops an output cannot grow it.
    std::deque<std::pair<uint32_t, uint64_t>> decodeInFlight;
    CmdDisplayFrame pendingCmd;
    bool pendingCmdReady = false;

    PumpStats stats;

    // 🎯T204.9 / 🎯T128.5 — durable content-addressed blob store backing
    // cmdCache (nullptr when disabled/unavailable). Declared before cmdCache,
    // which holds a raw pointer to it.
    std::unique_ptr<DiskBlobStore> blobStore;
    bool inventorySent = false;
    // SP2R de-duplication: hash → last request time.
    std::unordered_map<std::string, std::chrono::steady_clock::time_point> resendAsked;
    // 🎯T128 — content-addressed resource cache for SP2S frames.
    cmdstream::Cache cmdCache;
    // 🎯T256 — ordered full-sokol SP2S packet queue (never drops resource ops).
    std::vector<SokolPacket> sokolQueue;
    uint8_t transport = wire::kTransportH264;
    // 🎯T156 display fix: image uploads must survive display-frame skipping.
    // The pending display frame is latest-only, but a skipped frame may be
    // the one carrying cold image blobs — so images accumulate here
    // (append-only, frameMutex) and ride out with the next poll.
    std::vector<CmdImage> pendingImages;
    // 🎯T156 paced presentation: Wi-Fi delivers a metronomic 60 fps stream in
    // slightly uneven bursts. Present-on-arrival with skip-to-newest turned
    // that jitter into ~10 Hz hold-then-jump judder on the glass (measured:
    // 15-20 seq gaps per 2 s on Jevons with maxGap 17 ms — no stalls, pure
    // temporal aliasing). A two-frame FIFO presented one-per-vsync absorbs
    // arrival jitter; the depth cap keeps worst-case added latency ~33 ms
    // and prevents the standing-backlog failure the drain fix removed.
    std::deque<CmdDisplayFrame> cmdQueue;
    // Jitter-buffer priming: after an underrun, rebuffer to target depth
    // before resuming presents — otherwise the queue random-walks near
    // empty and every late Wi-Fi burst still reaches the glass as judder.
    bool cmdPrimed = false;
    // 🎯T158/T159 sideband state from the wire.
    std::atomic<int> armPending{-1};   // -1 none; else 0/1
    // 🎯T219.2/.5 SP2U requests awaiting glassfx::service (pump thread only).
    std::vector<std::vector<uint8_t>> glassEffects;
    // 🎯T219.3 SP2J latest-wins; textStarted gates SP2j upstream.
    std::mutex textMu;
    bool textPending = false;
    wire::TextInputControl textControl{};
    std::atomic<bool> textStarted{false};
    uint32_t metaSeq = 0;
    uint64_t metaServerUs = 0;
    static constexpr size_t kCmdQueueTarget = 2;
    static constexpr size_t kCmdQueueMax = 6;
    std::function<void(const wire::SessionConfig&)> onSessionConfigUpdate;
    std::function<void(const uint8_t*, size_t)> onAudioPacket;  // ge 🎯T218
    // A transport with a reader thread delivers SP2O there, unpaced by the
    // player loop; otherwise pump() dispatches it.
    void installAudioTap() {
        if (!conn) return;
        if (!onAudioPacket) {
            conn->setMessageTap(wire::kAudioMagic, nullptr);
            return;
        }
        conn->setMessageTap(wire::kAudioMagic, [fn = onAudioPacket](const char* d, size_t n) {
            if (n > sizeof(wire::MessageHeader))
                fn(reinterpret_cast<const uint8_t*>(d) + sizeof(wire::MessageHeader),
                   n - sizeof(wire::MessageHeader));
        });
    }

    // 🎯T220 performance attribution (main thread).
    perf::PerfMeter* perf = nullptr;

    // 🎯T219.4 SP2P payloads awaiting PlayerIap (pump → main loop).
    std::mutex iapMutex;
    std::vector<std::vector<uint8_t>> pendingIap;
    uint32_t extraStreamFeatures = 0;

    // 🎯T154 SP2T: last server→player durable dump (pollSp2tSnapshot).
    std::mutex sp2tMutex;
    std::vector<uint8_t> pendingSp2t;
    bool pendingSp2tReady = false;
};

PlayerWireBridge::PlayerWireBridge(Config config)
    : i_(std::make_unique<Impl>()) {
    i_->cfg = std::move(config);
    i_->blobStore = DiskBlobStore::openDefault();
    i_->cmdCache.setStore(i_->blobStore.get());
}

PlayerWireBridge::~PlayerWireBridge() = default;

bool PlayerWireBridge::connect(wire::SessionConfig& outConfig) {
    if (i_->cfg.connection) {
        i_->conn = i_->cfg.connection;
    } else {
        const std::string path = "/ws/wire?preference=" + i_->cfg.serverName
                               + "&name=" + i_->cfg.serverName;
        i_->conn = spyder::connectWebSocket(i_->cfg.host, i_->cfg.port, path,
                                        i_->cfg.connectTimeoutMs);
    }
    if (!i_->conn || !i_->conn->isOpen()) {
        SPDLOG_ERROR("PlayerWireBridge: failed to connect to stream relay");
        return false;
    }
    SPDLOG_INFO("PlayerWireBridge: connected to stream relay");
    i_->installAudioTap();  // ge 🎯T218

    // Wait for SessionConfig (skip unrelated housekeeping messages).
    while (i_->conn->isOpen()) {
        std::vector<char> msg;
        if (!i_->conn->recvBinary(msg) || msg.size() < 8) return false;
        uint32_t magic = 0;
        std::memcpy(&magic, msg.data(), 4);
        if (magic == wire::kSessionConfigMagic &&
            msg.size() >= sizeof(wire::MessageHeader) + wire::kSessionConfigMinBytes) {
            // 🎯T219.1: a v11 server sends 8 bytes; trailing fields read 0.
            outConfig = wire::SessionConfig{};
            std::memcpy(&outConfig,
                        msg.data() + sizeof(wire::MessageHeader),
                        std::min(msg.size() - sizeof(wire::MessageHeader),
                                 sizeof(wire::SessionConfig)));
            return true;
        }
    }
    return false;
}

void PlayerWireBridge::setOnSessionConfigUpdate(
        std::function<void(const wire::SessionConfig&)> fn) {
    i_->onSessionConfigUpdate = std::move(fn);
}

void PlayerWireBridge::setOnAudioPacket(
        std::function<void(const std::uint8_t*, std::size_t)> fn) {
    i_->onAudioPacket = std::move(fn);
    i_->installAudioTap();
}

bool PlayerWireBridge::sendDeviceInfo(const wire::DeviceInfo& devInfo) {
    if (!i_->conn || !i_->conn->isOpen()) return false;
    wire::DeviceInfo di = devInfo;
    di.magic = wire::kDeviceInfoMagic;
    di.version = wire::kProtocolVersion;
    di.capabilities = static_cast<uint8_t>(di.capabilities | wire::kCapH264);
#ifndef SPYDER_PLAYER_NO_SOKOL
    di.capabilities = static_cast<uint8_t>(di.capabilities | wire::kCapCommandStream);
#endif
    wire::MessageHeader hdr{};
    hdr.magic = wire::kDeviceInfoMagic;
    hdr.length = sizeof(wire::DeviceInfo);
    std::vector<uint8_t> msg(sizeof(hdr) + sizeof(di));
    std::memcpy(msg.data(), &hdr, sizeof(hdr));
    std::memcpy(msg.data() + sizeof(hdr), &di, sizeof(di));
    i_->conn->sendBinary(msg.data(), msg.size());
    // VideoDecoder is deferred until the first H.264 AU (see pump). Cmdstream
    // sessions never need VT/FFmpeg; constructing early was wasted work on the
    // post-DeviceInfo path that must stay lean on iOS.
    return true;
}

bool PlayerWireBridge::sendMotionSample(const wire::MotionSample& sample) {
    if (!i_->conn || !i_->conn->isOpen()) return false;
    wire::MessageHeader hdr{wire::kMotionSampleMagic,
                            static_cast<uint32_t>(sizeof(sample))};
    uint8_t msg[sizeof(hdr) + sizeof(sample)];
    std::memcpy(msg, &hdr, sizeof(hdr));
    std::memcpy(msg + sizeof(hdr), &sample, sizeof(sample));
    i_->conn->sendBinary(msg, sizeof(msg));
    return true;
}

bool PlayerWireBridge::sendPlayerCapabilities(const wire::PlayerCapabilities& caps) {
    if (!i_->conn || !i_->conn->isOpen()) return false;
    wire::PlayerCapabilities pc = caps;
    pc.magic = wire::kPlayerCapsMagic;
    if (pc.version == 0) pc.version = wire::kPlayerCapsVersion;
    // 🎯T204.9: this codec decodes BlobEx/BlobChunkEx and sends SP2R on a
    // miss; the inventory needs a durable store.
    pc.streamFeatures |= wire::kStreamFeatCompressedBlobs | wire::kStreamFeatBlobResend;
    pc.streamFeatures |= wire::kStreamFeatPerfReport;  // 🎯T220
    // 🎯T219.2/.5: every platform performs SP2U (GlassEffects_*.cpp).
    pc.streamFeatures |= wire::kStreamFeatGlassEffects;
    pc.streamFeatures |= wire::kStreamFeatTextInput;  // 🎯T219.3 SP2J / SP2j
    if (i_->blobStore) pc.streamFeatures |= wire::kStreamFeatBlobInventory;
    if (i_->onAudioPacket) pc.streamFeatures |= wire::kStreamFeatAudio;  // ge 🎯T218
    pc.streamFeatures |= i_->extraStreamFeatures;
    wire::MessageHeader hdr{};
    hdr.magic = wire::kPlayerCapsMagic;
    hdr.length = sizeof(wire::PlayerCapabilities);
    std::vector<uint8_t> msg(sizeof(hdr) + sizeof(pc));
    std::memcpy(msg.data(), &hdr, sizeof(hdr));
    std::memcpy(msg.data() + sizeof(hdr), &pc, sizeof(pc));
    i_->conn->sendBinary(msg.data(), msg.size());
    // 🎯T204.9: right behind SP2K, tell the server which blobs the durable
    // store can supply. Once per connection; the server holds the first
    // frame for the final record, so an empty store sends one empty record.
    if ((pc.streamFeatures & wire::kStreamFeatBlobInventory) && !i_->inventorySent) {
        i_->inventorySent = true;
        const auto t0 = std::chrono::steady_clock::now();
        const auto hashes = i_->blobStore->inventory();
        size_t bytes = 0;
        for (const auto& payload : cmdstream::encodeBlobInventory(hashes)) {
            wire::MessageHeader ih{wire::kBlobInventoryMagic,
                                   static_cast<uint32_t>(payload.size())};
            std::vector<uint8_t> m(sizeof(ih) + payload.size());
            std::memcpy(m.data(), &ih, sizeof(ih));
            std::memcpy(m.data() + sizeof(ih), payload.data(), payload.size());
            i_->conn->sendBinary(m.data(), m.size());
            bytes += m.size();
        }
        SPDLOG_INFO("PlayerWireBridge: SP2H inventory sent ({} blobs, {} MB on disk, "
                    "{} B on the wire, {} ms)",
                    hashes.size(), i_->blobStore->totalBytes() / (1024 * 1024), bytes,
                    std::chrono::duration_cast<std::chrono::milliseconds>(
                        std::chrono::steady_clock::now() - t0).count());
    }
    return true;
}

void PlayerWireBridge::sendBlobResendRequests() {
    // 🎯T204.9: BlobRefs the cache could not resolve (Reader::decode noted
    // them). Ask the server to forget + resend; re-ask a hash at most every
    // 2 s so a wedged stream cannot flood the uplink.
    auto missing = i_->cmdCache.takeMissing();
    if (missing.empty() || !i_->conn || !i_->conn->isOpen()) return;
    const auto now = std::chrono::steady_clock::now();
    std::vector<cmdstream::Hash> ask;
    for (const auto& h : missing) {
        const std::string k(reinterpret_cast<const char*>(h.data()), h.size());
        auto it = i_->resendAsked.find(k);
        if (it != i_->resendAsked.end() && now - it->second < std::chrono::seconds(2))
            continue;
        i_->resendAsked[k] = now;
        if (std::find(ask.begin(), ask.end(), h) == ask.end()) ask.push_back(h);
    }
    if (ask.empty()) return;
    const auto payload = cmdstream::encodeBlobResend(ask);
    wire::MessageHeader hdr{wire::kBlobResendMagic, static_cast<uint32_t>(payload.size())};
    std::vector<uint8_t> m(sizeof(hdr) + payload.size());
    std::memcpy(m.data(), &hdr, sizeof(hdr));
    std::memcpy(m.data() + sizeof(hdr), payload.data(), payload.size());
    i_->conn->sendBinary(m.data(), m.size());
    SPDLOG_WARN("PlayerWireBridge: SP2R resend request for {} blob(s) (first {})",
                ask.size(), cmdstream::hashHex(ask[0]));
}

bool PlayerWireBridge::sendSafeAreaUpdate(const wire::SafeAreaUpdate& sa) {
    if (!i_->conn || !i_->conn->isOpen()) return false;
    wire::SafeAreaUpdate msg = sa;
    msg.magic = wire::kSafeAreaMagic;
    wire::MessageHeader hdr{};
    hdr.magic = wire::kSafeAreaMagic;
    hdr.length = sizeof(wire::SafeAreaUpdate);
    std::vector<uint8_t> buf(sizeof(hdr) + sizeof(msg));
    std::memcpy(buf.data(), &hdr, sizeof(hdr));
    std::memcpy(buf.data() + sizeof(hdr), &msg, sizeof(msg));
    i_->conn->sendBinary(buf.data(), buf.size());
    return true;
}

bool PlayerWireBridge::sendLifecycle(const wire::ViewerLifecycle& life) {
    if (!i_->conn || !i_->conn->isOpen()) return false;
    wire::ViewerLifecycle msg = life;
    msg.magic = wire::kLifecycleMagic;
    wire::MessageHeader hdr{};
    hdr.magic = wire::kLifecycleMagic;
    hdr.length = sizeof(wire::ViewerLifecycle);
    std::vector<uint8_t> buf(sizeof(hdr) + sizeof(msg));
    std::memcpy(buf.data(), &hdr, sizeof(hdr));
    std::memcpy(buf.data() + sizeof(hdr), &msg, sizeof(msg));
    i_->conn->sendBinary(buf.data(), buf.size());
    return true;
}

bool PlayerWireBridge::sendSp2tSnapshot(const std::vector<uint8_t>& sqliteDump) {
    if (!i_->conn || !i_->conn->isOpen() || sqliteDump.empty()) return false;
    wire::MessageHeader hdr{};
    hdr.magic = wire::kSqlpipeMsgMagic;
    hdr.length = static_cast<uint32_t>(sqliteDump.size());
    std::vector<uint8_t> buf(sizeof(hdr) + sqliteDump.size());
    std::memcpy(buf.data(), &hdr, sizeof(hdr));
    std::memcpy(buf.data() + sizeof(hdr), sqliteDump.data(), sqliteDump.size());
    i_->conn->sendBinary(buf.data(), buf.size());
    SPDLOG_INFO("PlayerWireBridge: SP2T snapshot sent ({} bytes)", sqliteDump.size());
    return true;
}

bool PlayerWireBridge::pollSp2tSnapshot(std::vector<uint8_t>& outDump) {
    std::lock_guard<std::mutex> lock(i_->sp2tMutex);
    if (!i_->pendingSp2tReady) return false;
    outDump = std::move(i_->pendingSp2t);
    i_->pendingSp2t.clear();
    i_->pendingSp2tReady = false;
    return true;
}

void PlayerWireBridge::sendEvent(const SDL_Event& e) {
    if (!i_->conn || !i_->conn->isOpen()) return;
    wire::MessageHeader hdr{};
    hdr.magic = wire::kSdlEventMagic;
    hdr.length = sizeof(SDL_Event);
    std::vector<uint8_t> msg(sizeof(hdr) + sizeof(SDL_Event));
    std::memcpy(msg.data(), &hdr, sizeof(hdr));
    std::memcpy(msg.data() + sizeof(hdr), &e, sizeof(SDL_Event));
    i_->conn->sendBinary(msg.data(), msg.size());
}

bool PlayerWireBridge::pump() {
    if (!i_->conn) return false;
    i_->stats = {};
    // Drain the socket each pump, keeping only the NEWEST presentable frame
    // (the pending slot is latest-only, so older Presents are overwritten).
    // Stopping at the first frame (old rule: 4 msgs, one Present) let any
    // startup backlog become permanent standing display latency — ~0.5 s on
    // Jevons, felt as accelerometer lag (🎯T156). A byte budget still bounds
    // the worst case that motivated the old rule (eight ~11 MB Presents made
    // Android ~0.25 fps); small SP2S sprite-run frames drain in full.
    constexpr size_t kMaxBytesPerPump = 32u * 1024u * 1024u;
    // 🎯T220: and a wall-clock budget. On a slow link a message is always
    // partly available, so a byte budget alone kept this loop reading a
    // trickle for tens of seconds while nothing was drawn or logged. A fast
    // link drains its backlog from kernel buffers well inside the budget.
    constexpr auto kMaxPumpTime = std::chrono::milliseconds(50);
    const auto pumpStart = std::chrono::steady_clock::now();
    size_t pumpBytes = 0;
    sendBlobResendRequests();  // misses noted by last tick's replay
    bool haveDisplayFrame = false;
    while (i_->conn->isOpen() && i_->conn->available() > 0 &&
           pumpBytes < kMaxBytesPerPump &&
           std::chrono::steady_clock::now() - pumpStart < kMaxPumpTime) {
        std::vector<char> data;
        if (!i_->conn->recvBinary(data) || data.size() < 8) break;
        pumpBytes += data.size();
        uint64_t arrivalSteadyUs = 0, arrivalUnixUs = 0;  // 🎯T220
        perfArrival(*i_->conn, arrivalSteadyUs, arrivalUnixUs);

        uint32_t magic = 0;
        std::memcpy(&magic, data.data(), 4);
        if (magic == wire::kVideoStreamMagic) {
            if (i_->transport == wire::kTransportCommandStream) {
                // Drop any pre-negotiation H.264 AU so VideoDecoder is never
                // created during a cmdstream session.
                continue;
            }
            // 🎯T142: validate the wire length before deriving any pointer/size.
            // Guards unsigned underflow of (length - 5), 32-bit overflow of
            // (8 + length), and the OOB seq/AVCC reads on a malformed message.
            uint32_t seq = 0;
            const uint8_t* avccData = nullptr;
            size_t avccSize = 0;
            if (!detail::decodeVideoStreamMessage(data, seq, avccData, avccSize))
                continue;

            if (!i_->decoder) {
                i_->decoder = std::make_unique<VideoDecoder>(
                    [this](const VideoFrame& f) {
                        std::lock_guard<std::mutex> lock(i_->frameMutex);
                        i_->pending.format = f.format;
                        i_->pending.width = f.width;
                        i_->pending.height = f.height;
                        i_->pending.stride0 = f.strides[0];
                        i_->pending.stride1 = f.strides[1];
                        i_->pending.stride2 = f.strides[2];

                        auto copyPlane = [](std::vector<uint8_t>& dst,
                                            const uint8_t* src, int stride,
                                            int rows) {
                            if (!src || stride <= 0 || rows <= 0) {
                                dst.clear();
                                return;
                            }
                            size_t bytes = static_cast<size_t>(stride) * rows;
                            dst.assign(src, src + bytes);
                        };

                        switch (f.format) {
                        case VideoFrame::Format::BGRA:
                            copyPlane(i_->pending.plane0, f.planes[0],
                                      f.strides[0], f.height);
                            i_->pending.plane1.clear();
                            i_->pending.plane2.clear();
                            break;
                        case VideoFrame::Format::NV12:
                            copyPlane(i_->pending.plane0, f.planes[0],
                                      f.strides[0], f.height);
                            copyPlane(i_->pending.plane1, f.planes[1],
                                      f.strides[1], f.height / 2);
                            i_->pending.plane2.clear();
                            break;
                        case VideoFrame::Format::IYUV:
                            copyPlane(i_->pending.plane0, f.planes[0],
                                      f.strides[0], f.height);
                            copyPlane(i_->pending.plane1, f.planes[1],
                                      f.strides[1], f.height / 2);
                            copyPlane(i_->pending.plane2, f.planes[2],
                                      f.strides[2], f.height / 2);
                            break;
                        }
                        if (!i_->decodeInFlight.empty()) {
                            i_->pending.seq = i_->decodeInFlight.front().first;
                            i_->pending.serverUs = i_->decodeInFlight.front().second;
                            i_->decodeInFlight.pop_front();
                        } else {
                            i_->pending.seq = 0;
                            i_->pending.serverUs = 0;
                        }
                        i_->pendingReady = true;
                    });
                SPDLOG_INFO("PlayerWireBridge: VideoDecoder created (H.264 AU)");
            }

            auto frameNals = i_->avcc.parse(avccData, avccSize);
#ifndef __EMSCRIPTEN__
            if (i_->decoder && i_->avcc.paramsDirty && i_->avcc.hasParams()) {
                i_->decoder->setParameterSets(
                    i_->avcc.sps.data(), i_->avcc.sps.size(),
                    i_->avcc.pps.data(), i_->avcc.pps.size());
                i_->avcc.paramsDirty = false;
                SPDLOG_INFO("PlayerWireBridge: decoder initialized with SPS/PPS");
            }
#endif
            if (i_->decoder) {
                const bool keyframe =
                    data.size() > 8 && (static_cast<uint8_t>(data[8]) & 1) != 0;
                {
                    std::lock_guard<std::mutex> lock(i_->frameMutex);
                    i_->decodeInFlight.emplace_back(
                        seq, i_->metaSeq == seq ? i_->metaServerUs : 0);
                    if (i_->decodeInFlight.size() > kMaxDecodeInFlight)
                        i_->decodeInFlight.pop_front();
                }
                i_->decoder->decodeAccessUnit(avccData, avccSize, keyframe);
            }
            i_->stats.framesThisTick++;
            i_->stats.lastSeq = seq;
            haveDisplayFrame = true; // decoded into pending via callback soon
        } else if (magic == wire::kCommandStreamMagic) {
            // 🎯T128 / 🎯T256 — SP2S.
            if (data.size() < sizeof(wire::MessageHeader)) continue;
            uint32_t length = 0;
            std::memcpy(&length, data.data() + 4, 4);
            if (data.size() < sizeof(wire::MessageHeader) + length) continue;
            const auto* payload = reinterpret_cast<const uint8_t*>(
                data.data() + sizeof(wire::MessageHeader));

#ifndef SPYDER_PLAYER_NO_SOKOL
            // Peek past FrameBegin (+ any leading Blob/BlobRef ops) to detect
            // full sokol ops (Op::Sg* >= 50). Hand full sokol payloads verbatim
            // to SokolReplay in arrival order so resource state never drops.
            {
                cmdstream::Reader::Cursor peek{payload, payload + length, true};
                uint32_t peekSeq = 0;
                bool isFullSokol = false;
                bool sawBlobOp = false;
                std::vector<cmdstream::Hash> blobRefs;
                while (peek.remain()) {
                    const uint16_t raw = peek.u16();
                    if (!peek.ok) break;
                    const auto op = static_cast<cmdstream::Op>(raw);
                    if (op == cmdstream::Op::FrameBegin) {
                        peekSeq = peek.u32();
                        (void)peek.u8();
                        (void)peek.u16();
                        (void)peek.u16();
                        continue;
                    }
                    if (op == cmdstream::Op::Blob) {
                        (void)peek.hash();
                        const uint32_t sz = peek.u32();
                        (void)peek.bytes(sz);
                        sawBlobOp = true;
                        continue;
                    }
                    if (op == cmdstream::Op::BlobRef) {
                        blobRefs.push_back(peek.hash());
                        sawBlobOp = true;
                        continue;
                    }
                    if (op == cmdstream::Op::BlobChunk) {
                        (void)peek.hash();
                        (void)peek.u32(); // totalSize
                        (void)peek.u32(); // offset
                        const uint32_t sz = peek.u32();
                        (void)peek.bytes(sz);
                        isFullSokol = true;
                        sawBlobOp = true;
                        continue;
                    }
                    if (op == cmdstream::Op::BlobEx) {  // 🎯T204.9
                        (void)peek.hash();
                        (void)peek.u8();  // flags
                        (void)peek.u32(); // rawSize
                        const uint32_t sz = peek.u32();
                        (void)peek.bytes(sz);
                        sawBlobOp = true;
                        continue;
                    }
                    if (op == cmdstream::Op::BlobChunkEx) {
                        (void)peek.hash();
                        (void)peek.u8();  // flags
                        (void)peek.u32(); // totalRawSize
                        (void)peek.u32(); // rawOffset
                        (void)peek.u32(); // rawLen
                        const uint32_t sz = peek.u32();
                        (void)peek.bytes(sz);
                        isFullSokol = true;
                        sawBlobOp = true;
                        continue;
                    }
                    if (op == cmdstream::Op::FrameEnd || op == cmdstream::Op::End) {
                        if (sawBlobOp) isFullSokol = true;
                        break;
                    }
                    if (raw >= static_cast<uint16_t>(cmdstream::Op::SgMakeBuffer)) {
                        isFullSokol = true;
                    }
                    break;
                }
                if (isFullSokol) {
                    SokolPacket pkt;
                    pkt.seq = peekSeq;
                    pkt.serverUs = (i_->metaSeq == peekSeq) ? i_->metaServerUs : 0;
                    pkt.arrivalSteadyUs = arrivalSteadyUs;
                    if (i_->perf) i_->perf->onArrival(arrivalUnixUs, data.size(), pkt.serverUs);
                    pkt.payload.assign(payload, payload + length);
                    // BlobRefs the memory cache lacks start loading from the
                    // durable store now, off the render thread; the render
                    // loop holds the packet until they are resident.
                    for (const auto& h : blobRefs) {
                        if (i_->cmdCache.contains(h)) continue;
                        i_->cmdCache.prefetch(h);
                        pkt.blobRefs.push_back(h);
                    }
                    {
                        std::lock_guard<std::mutex> lock(i_->frameMutex);
                        i_->sokolQueue.push_back(std::move(pkt));
                    }
                    i_->stats.framesThisTick++;
                    i_->stats.lastSeq = peekSeq;
                    i_->stats.lastWireBytes = length;
                    i_->stats.cmdstream = true;
                    haveDisplayFrame = true;
                    continue;
                }
            }
#endif

            struct Ctx {
                cmdstream::Cache* cache = nullptr;
                DecodedFrame* out = nullptr;
                bool* ready = nullptr;
                CmdDisplayFrame* cmdOut = nullptr;
                bool* cmdReady = nullptr;
                std::mutex* mu = nullptr;
                bool gotPresent = false;
                bool gotSprite = false;
                uint32_t frameSeq = 0;
                size_t wireBytes = 0;
                CmdDisplayFrame building{};
            } ctx;
            ctx.cache = &i_->cmdCache;
            ctx.out = &i_->pending;
            ctx.ready = &i_->pendingReady;
            ctx.cmdOut = &i_->pendingCmd;
            ctx.cmdReady = &i_->pendingCmdReady;
            ctx.mu = &i_->frameMutex;
            ctx.wireBytes = length;

            cmdstream::Reader reader(&i_->cmdCache);
            auto visit = [](cmdstream::Op op, cmdstream::Reader::Cursor& c,
                            void* user) -> bool {
                using cmdstream::Op;
                auto* cx = static_cast<Ctx*>(user);
                switch (op) {
                case Op::FrameBegin:
                    cx->frameSeq = c.u32();
                    (void)c.u8();
                    {
                        const uint16_t cw = c.u16();
                        const uint16_t ch = c.u16();
                        cx->building = {};
                        cx->building.seq = cx->frameSeq;
                        cx->building.contentW = cw;
                        cx->building.contentH = ch;
                    }
                    return c.ok;
                case Op::FrameEnd: case Op::EndPass: case Op::Commit: case Op::End:
                case Op::Blob: case Op::BlobRef:
                    return true;
                case Op::MakeBuffer:
                    (void)c.u32(); (void)c.u32(); (void)c.u32(); (void)c.hash();
                    return c.ok;
                case Op::MakeImage: {
                    const uint32_t id = c.u32();
                    const uint16_t w = c.u16();
                    const uint16_t h = c.u16();
                    (void)c.u32(); // pixel format
                    const auto hash = c.hash();
                    if (!c.ok || !cx->cache) return false;
                    const auto* blob = cx->cache->get(hash);
                    if (!blob) return false;
                    CmdImage img;
                    img.id = id;
                    img.w = w;
                    img.h = h;
                    img.rgba = *blob;
                    cx->building.images.push_back(std::move(img));
                    return c.ok;
                }
                case Op::MakeSvg: {
                    const uint32_t id = c.u32();
                    const int16_t tw = static_cast<int16_t>(c.u16());
                    const int16_t th = static_cast<int16_t>(c.u16());
                    const auto hash = c.hash();
                    if (!c.ok || !cx->cache) return false;
                    const auto* blob = cx->cache->get(hash);
                    if (!blob) return false;
                    std::string_view svg(
                        reinterpret_cast<const char*>(blob->data()), blob->size());
                    auto px = spyder::rasterizeSvgToPixels(
                        svg, tw < 0 ? -1 : int(tw), th < 0 ? -1 : int(th));
                    if (px.isNull()) {
                        SPDLOG_WARN("SP2S MakeSvg: rasterize failed (id={})", id);
                        return false;
                    }
                    CmdImage img;
                    img.id = id;
                    img.w = static_cast<uint16_t>(px.width);
                    img.h = static_cast<uint16_t>(px.height);
                    img.rgba = std::move(px.rgba);
                    cx->building.images.push_back(std::move(img));
                    return c.ok;
                }
                case Op::MakeText: {
                    const uint32_t id = c.u32();
                    const float sizePt = c.f32();
                    const float r = c.f32(), g = c.f32(), b = c.f32(), a = c.f32();
                    const int32_t faceIndex = c.i32();
                    const auto fontHash = c.hash();
                    const auto textHash = c.hash();
                    if (!c.ok || !cx->cache) return false;
                    const auto* fontBlob = cx->cache->get(fontHash);
                    const auto* textBlob = cx->cache->get(textHash);
                    if (!fontBlob || !textBlob) return false;
                    std::string text(reinterpret_cast<const char*>(textBlob->data()),
                                    textBlob->size());
                    auto px = spyder::rasterizeTextToPixelsFromMemory(
                        text, fontBlob->data(), fontBlob->size(), faceIndex,
                        sizePt, {r, g, b, a});
                    if (px.isNull()) {
                        SPDLOG_WARN("SP2S MakeText: rasterize failed (id={})", id);
                        return false;
                    }
                    CmdImage img;
                    img.id = id;
                    img.w = static_cast<uint16_t>(px.width);
                    img.h = static_cast<uint16_t>(px.height);
                    img.rgba = std::move(px.rgba);
                    cx->building.images.push_back(std::move(img));
                    return c.ok;
                }
                case Op::MakeEncodedImage: {
                    const uint32_t id = c.u32();
                    const uint8_t format = c.u8();
                    const auto hash = c.hash();
                    if (!c.ok || !cx->cache) {
                        SPDLOG_WARN("SP2S MakeEncodedImage: cursor/cache bad "
                                    "(ok={} id={})", c.ok, id);
                        return false;
                    }
                    const auto* blob = cx->cache->get(hash);
                    if (!blob) {
                        SPDLOG_WARN("SP2S MakeEncodedImage: blob missing "
                                    "(id={} fmt={})", id, int(format));
                        return false;
                    }
                    (void)format; // PNG/JPEG both via SDL_image
                    SDL_IOStream* io = SDL_IOFromConstMem(blob->data(), blob->size());
                    if (!io) {
                        SPDLOG_WARN("SP2S MakeEncodedImage: SDL_IOFromConstMem "
                                    "failed (id={} {}B): {}",
                                    id, blob->size(), SDL_GetError());
                        return false;
                    }
                    SDL_Surface* raw = IMG_Load_IO(io, true);
                    if (!raw) {
                        SPDLOG_WARN("SP2S MakeEncodedImage: IMG_Load failed "
                                    "(id={}, {}B): {}",
                                    id, blob->size(), SDL_GetError());
                        return false;
                    }
                    SDL_Surface* rgba = raw;
                    bool owned = false;
                    if (raw->format != SDL_PIXELFORMAT_RGBA32) {
                        rgba = SDL_ConvertSurface(raw, SDL_PIXELFORMAT_RGBA32);
                        SDL_DestroySurface(raw);
                        owned = true;
                        if (!rgba) return false;
                    }
                    // Premultiply to match spyder::loadImage.
                    {
                        const int ww = rgba->w, hh = rgba->h, pitch = rgba->pitch;
                        auto* pixels = static_cast<uint8_t*>(rgba->pixels);
                        for (int y = 0; y < hh; ++y) {
                            uint8_t* row = pixels + size_t(y) * pitch;
                            for (int x = 0; x < ww; ++x) {
                                uint8_t* p = row + x * 4;
                                const uint32_t aa = p[3];
                                p[0] = static_cast<uint8_t>((p[0] * aa + 127u) / 255u);
                                p[1] = static_cast<uint8_t>((p[1] * aa + 127u) / 255u);
                                p[2] = static_cast<uint8_t>((p[2] * aa + 127u) / 255u);
                            }
                        }
                    }
                    CmdImage img;
                    img.id = id;
                    img.w = static_cast<uint16_t>(rgba->w);
                    img.h = static_cast<uint16_t>(rgba->h);
                    img.rgba.assign(static_cast<const uint8_t*>(rgba->pixels),
                                    static_cast<const uint8_t*>(rgba->pixels) +
                                        size_t(rgba->w) * size_t(rgba->h) * 4);
                    if (owned) SDL_DestroySurface(rgba);
                    else SDL_DestroySurface(raw);
                    cx->building.images.push_back(std::move(img));
                    return c.ok;
                }
                case Op::UpdateBuffer: case Op::UpdateImage:
                    (void)c.u32(); (void)c.hash();
                    return c.ok;
                case Op::DestroyBuffer: case Op::DestroyImage:
                    (void)c.u32();
                    return c.ok;
                case Op::BeginPass: {
                    uint8_t n = c.u8();
                    for (uint8_t i = 0; i < n * 4; ++i) (void)c.u32();
                    (void)c.u8();
                    return c.ok;
                }
                case Op::ApplyPipeline:
                    (void)c.u32();
                    return c.ok;
                case Op::ApplyBindings: {
                    uint8_t nv = c.u8();
                    for (uint8_t i = 0; i < nv; ++i) (void)c.u32();
                    (void)c.u32();
                    uint8_t ni = c.u8();
                    for (uint8_t i = 0; i < ni; ++i) (void)c.u32();
                    return c.ok;
                }
                case Op::ApplyUniforms:
                    (void)c.u8(); (void)c.hash();
                    return c.ok;
                case Op::Draw:
                    (void)c.i32(); (void)c.i32(); (void)c.i32();
                    return c.ok;
                case Op::SpriteRun: {
                    const uint32_t imageId = c.u32();
                    const uint16_t nVerts = c.u16();
                    const auto vh = c.hash();
                    const auto mh = c.hash();
                    if (!c.ok || !cx->cache) return false;
                    const auto* vb = cx->cache->get(vh);
                    const auto* mb = cx->cache->get(mh);
                    if (!vb || !mb) return false;
                    if (vb->size() < size_t(nVerts) * cmdstream::kSpriteVertexBytes)
                        return false;
                    if (mb->size() < 16 * sizeof(float)) return false;
                    CmdSpriteRun run;
                    run.imageId = imageId;
                    run.nVerts = nVerts;
                    run.verts = *vb;
                    std::memcpy(run.mvp, mb->data(), 16 * sizeof(float));
                    cx->building.runs.push_back(std::move(run));
                    cx->gotSprite = true;
                    return c.ok;
                }
                case Op::Present: {
                    const uint16_t w = c.u16();
                    const uint16_t h = c.u16();
                    const uint8_t format = c.u8();
                    const uint8_t encoding = c.u8();
                    const uint32_t rawSize = c.u32();
                    const cmdstream::Hash hash = c.hash();
                    if (!c.ok || !cx->cache) return false;
                    const auto* blob = cx->cache->get(hash);
                    if (!blob) return false;
                    if (format != cmdstream::kPresentBGRA8 &&
                        format != cmdstream::kPresentRGBA8) {
                        return false;
                    }
                    std::vector<uint8_t> pixels;
                    if (encoding == cmdstream::kPresentEncLz4) {
                        pixels.resize(rawSize);
                        const int n = LZ4_decompress_safe(
                            reinterpret_cast<const char*>(blob->data()),
                            reinterpret_cast<char*>(pixels.data()),
                            static_cast<int>(blob->size()),
                            static_cast<int>(rawSize));
                        if (n != static_cast<int>(rawSize)) return false;
                    } else if (encoding == cmdstream::kPresentEncRaw) {
                        if (blob->size() != rawSize) return false;
                        pixels = *blob;
                    } else {
                        return false;
                    }
                    {
                        std::lock_guard<std::mutex> lock(*cx->mu);
                        cx->out->format = VideoFrame::Format::BGRA;
                        cx->out->width = w;
                        cx->out->height = h;
                        cx->out->stride0 = static_cast<int>(w) * 4;
                        cx->out->stride1 = 0;
                        cx->out->stride2 = 0;
                        cx->out->plane0 = std::move(pixels);
                        cx->out->plane1.clear();
                        cx->out->plane2.clear();
                        if (format == cmdstream::kPresentRGBA8) {
                            auto& p = cx->out->plane0;
                            for (size_t i = 0; i + 3 < p.size(); i += 4)
                                std::swap(p[i], p[i + 2]);
                        }
                        *cx->ready = true;
                    }
                    cx->gotPresent = true;
                    cx->building.hasPresent = true;
                    return c.ok;
                }
                }
                return false;
            };
            if (!reader.decode({payload, length}, visit, &ctx)) {
                SPDLOG_WARN("PlayerWireBridge: SP2S decode failed (misses={})",
                            reader.stats().cacheMisses);
            } else if (ctx.gotSprite) {
                std::lock_guard<std::mutex> lock(i_->frameMutex);
                ctx.building.wireBytes = length;
                ctx.building.seq = ctx.frameSeq;
                if (i_->metaSeq == ctx.frameSeq)
                    ctx.building.serverUs = i_->metaServerUs;
                if (i_->perf)  // 🎯T220
                    i_->perf->onArrival(arrivalUnixUs, data.size(), ctx.building.serverUs);
                // Divert image uploads to the append-only channel FIRST —
                // frames may be dropped from the pacing queue under
                // pressure, and uploads must never be dropped with them.
                for (auto& img : ctx.building.images)
                    i_->pendingImages.push_back(std::move(img));
                ctx.building.images.clear();
                i_->cmdQueue.push_back(std::move(ctx.building));
                while (i_->cmdQueue.size() > Impl::kCmdQueueMax)
                    i_->cmdQueue.pop_front(); // overflow: shed oldest
                i_->pendingCmdReady = true;
                i_->stats.framesThisTick++;
                i_->stats.lastSeq = ctx.frameSeq;
                i_->stats.lastWireBytes = length;
                i_->stats.cmdstream = true;
                haveDisplayFrame = true;
                static uint32_t sprLog = 0;
                if (sprLog++ < 3 || (ctx.frameSeq % 60) == 0) {
                    SPDLOG_INFO("PlayerWireBridge: SP2S SpriteRun seq={} wire={}B "
                                "runs={} qdepth={} cache={} full={} refs={}",
                                ctx.frameSeq, length,
                                i_->cmdQueue.empty()
                                    ? 0 : i_->cmdQueue.back().runs.size(),
                                i_->cmdQueue.size(),
                                i_->cmdCache.size(),
                                reader.stats().fullBlobCount,
                                reader.stats().refBlobCount);
                }
            } else if (ctx.gotPresent) {
                i_->stats.framesThisTick++;
                i_->stats.lastSeq = ctx.frameSeq;
                i_->stats.lastWireBytes = length;
                haveDisplayFrame = true;
                static uint32_t presentLog = 0;
                if (presentLog++ < 3 || (ctx.frameSeq % 60) == 0) {
                    SPDLOG_INFO("PlayerWireBridge: SP2S Present seq={} wire={}B "
                                "cache={} full={} refs={}",
                                ctx.frameSeq, length, i_->cmdCache.size(),
                                reader.stats().fullBlobCount,
                                reader.stats().refBlobCount);
                }
            }
        } else if (magic == wire::kArmStateMagic &&
                   data.size() >= sizeof(wire::MessageHeader) + sizeof(wire::ArmState)) {
            wire::ArmState as{};
            std::memcpy(&as, data.data() + sizeof(wire::MessageHeader), sizeof(as));
            i_->armPending.store(as.armed ? 1 : 0);
            SPDLOG_INFO("PlayerWireBridge: SP2A arm={}", int(as.armed));
        } else if (magic == wire::kGlassEffectMagic) {
            // 🎯T219.2/.5: performed on the main loop by glassfx::service.
            i_->glassEffects.emplace_back(
                data.begin() + static_cast<std::ptrdiff_t>(sizeof(wire::MessageHeader)),
                data.end());
        } else if (magic == wire::kTextInputControlMagic) {
            // 🎯T219.3 SP2J: game started / stopped text input or moved it.
            wire::TextInputControl tc{};
            if (textinput::parseControl(
                    reinterpret_cast<const uint8_t*>(data.data()) + sizeof(wire::MessageHeader),
                    data.size() - sizeof(wire::MessageHeader), tc)) {
                if (tc.flags & wire::kTextInputActive) i_->textStarted.store(true);
                std::lock_guard<std::mutex> lk(i_->textMu);
                i_->textControl = tc;
                i_->textPending = true;
            }
        } else if (magic == wire::kFrameMetaMagic &&
                   data.size() >= sizeof(wire::MessageHeader) + sizeof(wire::FrameMeta)) {
            wire::FrameMeta fm{};
            std::memcpy(&fm, data.data() + sizeof(wire::MessageHeader), sizeof(fm));
            i_->metaSeq = fm.seq;
            i_->metaServerUs = fm.serverUs;
        } else if (magic == wire::kPerfReportMagic &&
                   data.size() >= sizeof(wire::MessageHeader) + 8) {
            // 🎯T220 SP2Z: the server's production window (+ clock echo).
            wire::PerfReport rep{};
            std::memcpy(&rep, data.data() + sizeof(wire::MessageHeader),
                        std::min(data.size() - sizeof(wire::MessageHeader), sizeof(rep)));
            if (rep.magic == wire::kPerfReportMagic && rep.version != 0 && i_->perf)
                i_->perf->onServerReport(rep, arrivalUnixUs, arrivalSteadyUs);
        } else if (magic == wire::kSessionConfigMagic &&
                   data.size() >= sizeof(wire::MessageHeader) + wire::kSessionConfigMinBytes) {
            wire::SessionConfig sc{};
            std::memcpy(&sc, data.data() + sizeof(wire::MessageHeader),
                        std::min(data.size() - sizeof(wire::MessageHeader), sizeof(sc)));
            i_->transport = sc.transport;
            SPDLOG_INFO("PlayerWireBridge: SessionConfig update transport={}",
                        sc.transport == wire::kTransportCommandStream ? "cmdstream" : "h264");
            if (i_->onSessionConfigUpdate) i_->onSessionConfigUpdate(sc);
        } else if (magic == wire::kAudioMagic) {
            // ge 🎯T218: game audio — decoded and queued by StreamAudio.
            if (i_->onAudioPacket)
                i_->onAudioPacket(reinterpret_cast<const uint8_t*>(data.data()) +
                                      sizeof(wire::MessageHeader),
                                  data.size() - sizeof(wire::MessageHeader));
        } else if (magic == wire::kIapRequestMagic) {
            // 🎯T219.4 SP2P: purchase / restore / cancel for PlayerIap.
            std::lock_guard<std::mutex> lock(i_->iapMutex);
            i_->pendingIap.emplace_back(
                data.begin() + static_cast<std::ptrdiff_t>(sizeof(wire::MessageHeader)),
                data.end());
        } else if (magic == wire::kServerAssignedMagic) {
            SPDLOG_INFO("PlayerWireBridge: server assigned");
        } else if (magic == wire::kSessionEndMagic) {
            SPDLOG_INFO("PlayerWireBridge: session ended");
        } else if (magic == wire::kSqlpipeMsgMagic &&
                   data.size() > sizeof(wire::MessageHeader)) {
            // 🎯T154 SP2T: server→player durable push (full sqlite dump).
            const size_t n = data.size() - sizeof(wire::MessageHeader);
            std::lock_guard<std::mutex> lock(i_->sp2tMutex);
            i_->pendingSp2t.assign(
                data.begin() + static_cast<std::ptrdiff_t>(sizeof(wire::MessageHeader)),
                data.end());
            i_->pendingSp2tReady = true;
            SPDLOG_INFO("PlayerWireBridge: SP2T snapshot received ({} bytes)", n);
        }
        // Unknown magics are ignored (relay is agnostic; player is tolerant).
    }
    return i_->conn->isOpen();
}

bool PlayerWireBridge::pollFrame(DecodedFrame& out) {
    std::lock_guard<std::mutex> lock(i_->frameMutex);
    if (!i_->pendingReady) return false;
    std::swap(out, i_->pending);
    i_->pendingReady = false;
    return true;
}

bool PlayerWireBridge::pollSokolPackets(std::vector<SokolPacket>& out) {
    std::lock_guard<std::mutex> lock(i_->frameMutex);
    if (i_->sokolQueue.empty()) return false;
    out.swap(i_->sokolQueue);
    i_->sokolQueue.clear();
    return true;
}

cmdstream::Cache* PlayerWireBridge::cmdCache() {
    return &i_->cmdCache;
}

bool PlayerWireBridge::pollIapRequests(std::vector<std::vector<uint8_t>>& out) {
    std::lock_guard<std::mutex> lock(i_->iapMutex);
    if (i_->pendingIap.empty()) return false;
    out = std::move(i_->pendingIap);
    i_->pendingIap.clear();
    return true;
}

bool PlayerWireBridge::sendIapResult(const std::vector<uint8_t>& payload) {
    if (!i_->conn || !i_->conn->isOpen()) return false;
    wire::MessageHeader hdr{wire::kIapResultMagic, static_cast<uint32_t>(payload.size())};
    std::vector<uint8_t> buf(sizeof(hdr) + payload.size());
    std::memcpy(buf.data(), &hdr, sizeof(hdr));
    std::memcpy(buf.data() + sizeof(hdr), payload.data(), payload.size());
    i_->conn->sendBinary(buf.data(), buf.size());
    return true;
}

void PlayerWireBridge::addStreamFeatures(uint32_t bits) { i_->extraStreamFeatures |= bits; }

int PlayerWireBridge::pollArmState() {
    return i_->armPending.exchange(-1);
}

bool PlayerWireBridge::pollGlassEffects(std::vector<std::vector<uint8_t>>& out) {
    if (i_->glassEffects.empty()) return false;
    out.swap(i_->glassEffects);
    i_->glassEffects.clear();
    return true;
}

bool PlayerWireBridge::sendGlassEffectReply(const std::vector<uint8_t>& payload) {
    if (!i_->conn || !i_->conn->isOpen()) return false;
    wire::MessageHeader hdr{wire::kGlassEffectReplyMagic,
                            static_cast<uint32_t>(payload.size())};
    std::vector<uint8_t> buf(sizeof(hdr) + payload.size());
    std::memcpy(buf.data(), &hdr, sizeof(hdr));
    std::memcpy(buf.data() + sizeof(hdr), payload.data(), payload.size());
    i_->conn->sendBinary(buf.data(), buf.size());
    return true;
}

bool PlayerWireBridge::pollTextInputControl(wire::TextInputControl& out) {
    std::lock_guard<std::mutex> lk(i_->textMu);
    if (!i_->textPending) return false;
    out = i_->textControl;
    i_->textPending = false;
    return true;
}

void PlayerWireBridge::sendTextEvent(uint8_t kind, const std::string& text,
                                     int32_t start, int32_t length) {
    if (!i_->textStarted.load() || !i_->conn || !i_->conn->isOpen()) return;
    const auto msg = textinput::encodeEvent({kind, text, start, length});
    i_->conn->sendBinary(msg.data(), msg.size());
    SPDLOG_INFO("PlayerWireBridge: SP2j {} '{}' ({} bytes)",
                kind == wire::kTextEventCommit ? "commit" : "editing", text, text.size());
}

bool PlayerWireBridge::pollCmdFrame(CmdDisplayFrame& out) {
    std::lock_guard<std::mutex> lock(i_->frameMutex);
    if (i_->cmdQueue.empty()) {
        i_->pendingCmdReady = false;
        return false;
    }
    // Prime ONLY at session start. Mid-session rebuffering after an
    // underrun amplifies every small Wi-Fi aggregation gap into a longer
    // hold (measured: ~33 ms arrival gaps became 50-67 ms holds at 2 Hz);
    // resuming on the first available frame keeps holds at the size of the
    // actual gap, and the deeper cap absorbs the catch-up burst unshed.
    if (!i_->cmdPrimed) {
        if (i_->cmdQueue.size() < Impl::kCmdQueueTarget) return false;
        i_->cmdPrimed = true;
    }
    // No eager trimming here: normal Wi-Fi coalescing delivers 2-3 frame
    // bursts, and skipping them re-creates the hold-then-jump judder this
    // queue exists to absorb. Overflow shedding lives at the push side
    // (kCmdQueueMax caps worst-case added latency at ~66 ms); polls just
    // play frames out in arrival order, one per vsync.
    out = std::move(i_->cmdQueue.front());
    i_->cmdQueue.pop_front();
    // All images accumulated since the last poll (including from any
    // skipped frames) ride out with this one, in arrival order.
    out.images = std::move(i_->pendingImages);
    i_->pendingImages.clear();
    i_->pendingCmdReady = !i_->cmdQueue.empty();
    return true;
}

void PlayerWireBridge::setPerfMeter(perf::PerfMeter* meter) { i_->perf = meter; }

void PlayerWireBridge::sendPerfPing(uint32_t displayMilliHz) {
    // Only a server that has sent SP2Z understands SP2z (🎯T220 gating).
    if (!i_->perf || !i_->perf->serverSeen() || !i_->conn || !i_->conn->isOpen()) return;
    wire::PerfPing ping{};
    ping.playerUs = static_cast<uint64_t>(
        std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::system_clock::now().time_since_epoch()).count());
    // ge 🎯T224 pacing report (v2 fields; a v1 server ignores them).
    const auto pace = i_->perf->takePace(static_cast<uint64_t>(
        std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now().time_since_epoch()).count()));
    constexpr uint32_t kU16Max = 0xFFFF;
    ping.displayMilliHz = displayMilliHz;
    ping.paceWindowUs = static_cast<uint32_t>(std::min<uint64_t>(pace.windowUs, 0xFFFFFFFFu));
    ping.presented = static_cast<uint16_t>(std::min(pace.presented, kU16Max));
    ping.shed = static_cast<uint16_t>(std::min(pace.shed, kU16Max));
    ping.arrived = static_cast<uint16_t>(std::min(pace.arrived, kU16Max));
    wire::MessageHeader hdr{wire::kPerfPingMagic, static_cast<uint32_t>(sizeof(ping))};
    std::vector<uint8_t> m(sizeof(hdr) + sizeof(ping));
    std::memcpy(m.data(), &hdr, sizeof(hdr));
    std::memcpy(m.data() + sizeof(hdr), &ping, sizeof(ping));
    i_->conn->sendBinary(m.data(), m.size());
}

PlayerWireBridge::PumpStats PlayerWireBridge::lastPumpStats() const {
    return i_->stats;
}

bool PlayerWireBridge::isOpen() const {
    return i_->conn && i_->conn->isOpen();
}

void PlayerWireBridge::close() {
    if (i_->decoder) i_->decoder->flush();
    if (i_->conn) i_->conn->close();
}

} // namespace spyder
