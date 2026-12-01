// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Android H.264 decoder: the device's hardware decoder (NDK MediaCodec) first,
// FFmpeg software decode as the fallback (🎯T255).
//
// Why hardware: on the Pixel Tablet at 2560×1600 / 60 fps the Exynos H.264
// decoder runs at ~300 fps and, once the stream declares no frame reordering
// (ge 🎯T128.10), delivers each frame ~16 ms after it is queued. FFmpeg's
// software path adds a parser frame and a frame-thread frame on top of its
// decode time.
//
// Why a fallback: hardware decoders vary by device. The April 2026 switch to
// FFmpeg cited CSD start codes, BGRA output that silently fails, and output
// "starvation". Start codes are handled here; "starvation" matches the
// reorder hold ge's SPS rewrite removes. Anything else — a codec that will not
// start, an output layout the player cannot upload, or no output for
// kStallLimitAccessUnits access units — switches this decoder to FFmpeg for
// the rest of the session, with the reason logged.
//
// Each wire access unit is queued as one MediaCodec input buffer. A dedicated
// thread drains output so a frame is delivered as soon as the hardware
// produces it, not when the next access unit arrives.

#ifdef __ANDROID__

#include <player/VideoDecoder.h>

#include "FfmpegH264Decoder.h"

#include <media/NdkMediaCodec.h>
#include <media/NdkMediaFormat.h>
#include <spdlog/spdlog.h>
#include <sys/system_properties.h>

#include <algorithm>
#include <array>
#include <atomic>
#include <dlfcn.h>
#include <chrono>
#include <cstring>
#include <thread>
#include <vector>

namespace spyder {

namespace {

constexpr const char* kMimeAvc = "video/avc";
constexpr const char* kKeyLowLatency = "low-latency";    // API 30+
constexpr const char* kKeyPriority = "priority";         // 0 = realtime
constexpr const char* kKeyStride = "stride";
constexpr const char* kKeySliceHeight = "slice-height";
constexpr const char* kKeyCropLeft = "crop-left";
constexpr const char* kKeyCropRight = "crop-right";
constexpr const char* kKeyCropTop = "crop-top";
constexpr const char* kKeyCropBottom = "crop-bottom";

// MediaCodecInfo.CodecCapabilities colour formats the player can upload.
constexpr int32_t kColorFormatYuv420Planar = 19;      // I420 → IYUV
constexpr int32_t kColorFormatYuv420SemiPlanar = 21;  // NV12

// Configure-time size hint only; the real size arrives with the first
// output-format change.
constexpr int32_t kHintWidth = 1920;
constexpr int32_t kHintHeight = 1080;
constexpr int32_t kMaxInputBytes = 4 * 1024 * 1024;
constexpr int32_t kRealtimePriority = 0;

constexpr int64_t kInputWaitUs = 100'000;
constexpr int64_t kOutputWaitUs = 10'000;
constexpr int64_t kFrameIntervalUs = 16'667;
// Half a second at 60 fps. A stream without ge's no-reorder flag still emits
// after ~7 access units, so this only trips on a decoder that has stopped.
constexpr int kStallLimitAccessUnits = 30;

constexpr uint8_t kStartCode[] = {0x00, 0x00, 0x00, 0x01};

// Developer override, settable without root:
//   adb shell setprop debug.spyder.video_decoder ffmpeg
// forces the software path (for comparison or to rule the hardware out).
constexpr const char* kDecoderOverrideProperty = "debug.spyder.video_decoder";
constexpr const char* kDecoderOverrideFfmpeg = "ffmpeg";

bool softwareForced() {
    char value[PROP_VALUE_MAX] = {};
    return __system_property_get(kDecoderOverrideProperty, value) > 0 &&
           std::strcmp(value, kDecoderOverrideFfmpeg) == 0;
}

// Decode-delay telemetry: queue time per in-flight access unit, keyed by pts
// slot, and one summary log line per kDelayReportFrames outputs.
constexpr size_t kDelaySlots = 64;
constexpr size_t kDelayReportFrames = 300;

int64_t nowUs() {
    return std::chrono::duration_cast<std::chrono::microseconds>(
               std::chrono::steady_clock::now().time_since_epoch())
        .count();
}

size_t delaySlot(int64_t pts) {
    return static_cast<size_t>(pts / kFrameIntervalUs) % kDelaySlots;
}

std::vector<uint8_t> withStartCode(const uint8_t* data, size_t size) {
    std::vector<uint8_t> out;
    const bool has = size >= 4 && data[0] == 0 && data[1] == 0 && data[2] == 0 && data[3] == 1;
    if (!has) out.assign(kStartCode, kStartCode + sizeof kStartCode);
    out.insert(out.end(), data, data + size);
    return out;
}

std::vector<uint8_t> avccToAnnexB(const uint8_t* avcc, size_t size) {
    std::vector<uint8_t> out;
    out.reserve(size + 16);
    size_t off = 0;
    while (off + 4 <= size) {
        const uint32_t len = (uint32_t(avcc[off]) << 24) | (uint32_t(avcc[off + 1]) << 16) |
                             (uint32_t(avcc[off + 2]) << 8) | uint32_t(avcc[off + 3]);
        off += 4;
        if (len == 0 || len > size - off) break;
        out.insert(out.end(), kStartCode, kStartCode + sizeof kStartCode);
        out.insert(out.end(), avcc + off, avcc + off + len);
        off += len;
    }
    return out;
}

int32_t getInt(AMediaFormat* fmt, const char* key, int32_t fallback) {
    int32_t v = 0;
    return AMediaFormat_getInt32(fmt, key, &v) ? v : fallback;
}

} // namespace

struct VideoDecoder::M {
    FrameCallback callback;
    std::vector<uint8_t> sps;  // raw NAL bodies, as the pump passes them
    std::vector<uint8_t> pps;

    // Hardware path. `codec` is created/destroyed on the feeding thread with
    // the drain thread stopped; the drain thread only dequeues/releases.
    AMediaCodec* codec = nullptr;
    std::thread drainThread;
    std::atomic<bool> draining{false};
    std::atomic<bool> hwFailed{false};
    std::atomic<int> sinceOutput{0};
    int64_t pts = 0;
    std::array<std::atomic<int64_t>, kDelaySlots> queuedAtUs{};
    std::vector<float> delaysMs;  // drain thread only

    // Output layout; touched only by the drain thread.
    int width = 0, height = 0, stride = 0, sliceHeight = 0;
    int cropLeft = 0, cropTop = 0;
    int32_t colorFormat = 0;
    bool warnedSize = false;

    // Software fallback; touched only by the feeding thread.
    std::unique_ptr<FfmpegH264Decoder> sw;

    ~M() { stopHardware(); }

    bool startHardware();
    void stopHardware();
    void drainLoop();
    void readOutputFormat();
    void deliver(const uint8_t* buf, const AMediaCodecBufferInfo& info);
    void queue(const uint8_t* annexB, size_t size);
    void switchToSoftware(const char* why);
};

bool VideoDecoder::M::startHardware() {
    codec = AMediaCodec_createDecoderByType(kMimeAvc);
    if (!codec) {
        SPDLOG_WARN("VideoDecoder: no MediaCodec decoder for {}", kMimeAvc);
        return false;
    }
    const auto csd0 = withStartCode(sps.data(), sps.size());
    const auto csd1 = withStartCode(pps.data(), pps.size());
    AMediaFormat* fmt = AMediaFormat_new();
    AMediaFormat_setString(fmt, AMEDIAFORMAT_KEY_MIME, kMimeAvc);
    AMediaFormat_setInt32(fmt, AMEDIAFORMAT_KEY_WIDTH, kHintWidth);
    AMediaFormat_setInt32(fmt, AMEDIAFORMAT_KEY_HEIGHT, kHintHeight);
    AMediaFormat_setInt32(fmt, AMEDIAFORMAT_KEY_MAX_INPUT_SIZE, kMaxInputBytes);
    AMediaFormat_setInt32(fmt, AMEDIAFORMAT_KEY_COLOR_FORMAT, kColorFormatYuv420SemiPlanar);
    AMediaFormat_setInt32(fmt, kKeyLowLatency, 1);
    AMediaFormat_setInt32(fmt, kKeyPriority, kRealtimePriority);
    AMediaFormat_setBuffer(fmt, "csd-0", csd0.data(), csd0.size());
    AMediaFormat_setBuffer(fmt, "csd-1", csd1.data(), csd1.size());
    media_status_t st = AMediaCodec_configure(codec, fmt, nullptr, nullptr, 0);
    AMediaFormat_delete(fmt);
    if (st == AMEDIA_OK) st = AMediaCodec_start(codec);
    if (st != AMEDIA_OK) {
        SPDLOG_WARN("VideoDecoder: MediaCodec configure/start failed ({})", static_cast<int>(st));
        AMediaCodec_delete(codec);
        codec = nullptr;
        return false;
    }
    // AMediaCodec_getName is API 28; the player's floor is 26, so resolve it
    // at runtime and skip the log line on older devices.
    using GetName = media_status_t (*)(AMediaCodec*, char**);
    using ReleaseName = void (*)(AMediaCodec*, char*);
    auto getName = reinterpret_cast<GetName>(dlsym(RTLD_DEFAULT, "AMediaCodec_getName"));
    auto releaseName =
        reinterpret_cast<ReleaseName>(dlsym(RTLD_DEFAULT, "AMediaCodec_releaseName"));
    char* name = nullptr;
    if (getName && releaseName && getName(codec, &name) == AMEDIA_OK && name) {
        SPDLOG_INFO("VideoDecoder: hardware path, MediaCodec {}", name);
        releaseName(codec, name);
    } else {
        SPDLOG_INFO("VideoDecoder: hardware path, MediaCodec");
    }
    hwFailed = false;
    sinceOutput = 0;
    draining = true;
    drainThread = std::thread([this] { drainLoop(); });
    return true;
}

void VideoDecoder::M::stopHardware() {
    draining = false;
    if (drainThread.joinable()) drainThread.join();
    if (codec) {
        AMediaCodec_stop(codec);
        AMediaCodec_delete(codec);
        codec = nullptr;
    }
}

void VideoDecoder::M::readOutputFormat() {
    AMediaFormat* fmt = AMediaCodec_getOutputFormat(codec);
    if (!fmt) return;
    width = getInt(fmt, AMEDIAFORMAT_KEY_WIDTH, width);
    height = getInt(fmt, AMEDIAFORMAT_KEY_HEIGHT, height);
    colorFormat = getInt(fmt, AMEDIAFORMAT_KEY_COLOR_FORMAT, colorFormat);
    stride = getInt(fmt, kKeyStride, width);
    sliceHeight = getInt(fmt, kKeySliceHeight, height);
    cropLeft = getInt(fmt, kKeyCropLeft, 0);
    cropTop = getInt(fmt, kKeyCropTop, 0);
    const int32_t right = getInt(fmt, kKeyCropRight, -1);
    const int32_t bottom = getInt(fmt, kKeyCropBottom, -1);
    AMediaFormat_delete(fmt);
    if (right >= cropLeft) width = right - cropLeft + 1;
    if (bottom >= cropTop) height = bottom - cropTop + 1;
    if (stride < width) stride = width;
    if (sliceHeight < height + cropTop) sliceHeight = height + cropTop;
    SPDLOG_INFO("VideoDecoder: output {}x{} stride={} slice={} crop=({},{}) colour={}",
                width, height, stride, sliceHeight, cropLeft, cropTop, colorFormat);
    if (colorFormat != kColorFormatYuv420SemiPlanar && colorFormat != kColorFormatYuv420Planar) {
        SPDLOG_WARN("VideoDecoder: MediaCodec output colour format {} is not uploadable",
                    colorFormat);
        hwFailed = true;
    }
}

void VideoDecoder::M::deliver(const uint8_t* buf, const AMediaCodecBufferInfo& info) {
    const uint8_t* base = buf + info.offset;
    const size_t avail = static_cast<size_t>(info.size);
    const size_t lumaBytes = static_cast<size_t>(stride) * sliceHeight;

    VideoFrame f;
    f.width = width;
    f.height = height;
    f.planes[0] = base + static_cast<size_t>(cropTop) * stride + cropLeft;
    f.strides[0] = stride;
    size_t end = 0;  // bytes the last chroma row we read reaches
    if (colorFormat == kColorFormatYuv420SemiPlanar) {
        f.format = VideoFrame::Format::NV12;
        const uint8_t* uv = base + lumaBytes;
        f.planes[1] = uv + static_cast<size_t>(cropTop / 2) * stride + (cropLeft & ~1);
        f.strides[1] = stride;
        end = lumaBytes + static_cast<size_t>((cropTop + height) / 2) * stride;
    } else {
        f.format = VideoFrame::Format::IYUV;
        const int cstride = stride / 2;
        const size_t chromaBytes = static_cast<size_t>(cstride) * (sliceHeight / 2);
        const uint8_t* u = base + lumaBytes;
        const uint8_t* v = u + chromaBytes;
        const size_t cropOff = static_cast<size_t>(cropTop / 2) * cstride + cropLeft / 2;
        f.planes[1] = u + cropOff;
        f.planes[2] = v + cropOff;
        f.strides[1] = cstride;
        f.strides[2] = cstride;
        end = lumaBytes + chromaBytes + static_cast<size_t>((cropTop + height) / 2) * cstride;
    }
    if (width <= 0 || height <= 0 || end > avail) {
        if (!warnedSize) {
            warnedSize = true;
            SPDLOG_WARN("VideoDecoder: output buffer {} B too small for {}x{} stride {} slice {}",
                        avail, width, height, stride, sliceHeight);
        }
        return;
    }
    callback(f);
}

void VideoDecoder::M::drainLoop() {
    while (draining) {
        AMediaCodecBufferInfo info{};
        const ssize_t idx = AMediaCodec_dequeueOutputBuffer(codec, &info, kOutputWaitUs);
        if (idx == AMEDIACODEC_INFO_OUTPUT_FORMAT_CHANGED) {
            readOutputFormat();
            continue;
        }
        if (idx == AMEDIACODEC_INFO_TRY_AGAIN_LATER ||
            idx == AMEDIACODEC_INFO_OUTPUT_BUFFERS_CHANGED) {
            continue;
        }
        if (idx < 0) {
            SPDLOG_WARN("VideoDecoder: MediaCodec dequeueOutputBuffer error {}", idx);
            hwFailed = true;
            return;
        }
        size_t size = 0;
        const uint8_t* buf = AMediaCodec_getOutputBuffer(codec, static_cast<size_t>(idx), &size);
        if (buf && info.size > 0 && !hwFailed) {
            if (width == 0) readOutputFormat();  // some decoders skip the format event
            if (!hwFailed) deliver(buf, info);
        }
        AMediaCodec_releaseOutputBuffer(codec, static_cast<size_t>(idx), false);
        sinceOutput = 0;
        const int64_t queuedAt = queuedAtUs[delaySlot(info.presentationTimeUs)].load();
        if (queuedAt > 0) delaysMs.push_back(float(nowUs() - queuedAt) / 1000.f);
        if (delaysMs.size() >= kDelayReportFrames) {
            std::sort(delaysMs.begin(), delaysMs.end());
            const size_t n = delaysMs.size();
            SPDLOG_INFO("VideoDecoder: hardware decode delay over {} frames: "
                        "p50={:.1f} p95={:.1f} max={:.1f} ms",
                        n, delaysMs[n / 2], delaysMs[n * 95 / 100], delaysMs[n - 1]);
            delaysMs.clear();
        }
    }
}

void VideoDecoder::M::queue(const uint8_t* annexB, size_t size) {
    const ssize_t idx = AMediaCodec_dequeueInputBuffer(codec, kInputWaitUs);
    if (idx < 0) {
        if (idx != AMEDIACODEC_INFO_TRY_AGAIN_LATER) hwFailed = true;
        SPDLOG_WARN("VideoDecoder: no MediaCodec input buffer ({}); access unit dropped", idx);
        ++sinceOutput;
        return;
    }
    size_t cap = 0;
    uint8_t* in = AMediaCodec_getInputBuffer(codec, static_cast<size_t>(idx), &cap);
    if (!in || size > cap) {
        SPDLOG_WARN("VideoDecoder: access unit {} B exceeds input buffer {} B", size, cap);
        AMediaCodec_queueInputBuffer(codec, static_cast<size_t>(idx), 0, 0, pts, 0);
        hwFailed = true;
        return;
    }
    std::memcpy(in, annexB, size);
    queuedAtUs[delaySlot(pts)].store(nowUs());  // before queueing: output may race back
    if (AMediaCodec_queueInputBuffer(codec, static_cast<size_t>(idx), 0, size, pts, 0) !=
        AMEDIA_OK) {
        hwFailed = true;
        return;
    }
    pts += kFrameIntervalUs;
    ++sinceOutput;
}

void VideoDecoder::M::switchToSoftware(const char* why) {
    SPDLOG_WARN("VideoDecoder: switching to FFmpeg software decode: {}", why);
    stopHardware();
    sw = std::make_unique<FfmpegH264Decoder>(callback);
    if (!sps.empty() && !pps.empty())
        sw->setParameterSets(sps.data(), sps.size(), pps.data(), pps.size());
}

VideoDecoder::VideoDecoder(FrameCallback onFrame) : m(std::make_unique<M>()) {
    m->callback = std::move(onFrame);
    if (softwareForced()) {
        SPDLOG_INFO("VideoDecoder: {}={} — software path", kDecoderOverrideProperty,
                    kDecoderOverrideFfmpeg);
        m->sw = std::make_unique<FfmpegH264Decoder>(m->callback);
    }
}

VideoDecoder::~VideoDecoder() = default;

void VideoDecoder::setParameterSets(const uint8_t* sps, size_t spsSize,
                                     const uint8_t* pps, size_t ppsSize) {
    const bool changed = m->sps.size() != spsSize || m->pps.size() != ppsSize ||
                         std::memcmp(m->sps.data(), sps, spsSize) != 0 ||
                         std::memcmp(m->pps.data(), pps, ppsSize) != 0;
    m->sps.assign(sps, sps + spsSize);
    m->pps.assign(pps, pps + ppsSize);
    if (m->sw) {
        m->sw->setParameterSets(sps, spsSize, pps, ppsSize);
        return;
    }
    if (m->codec && !changed) return;
    m->stopHardware();
    if (!m->startHardware()) m->switchToSoftware("MediaCodec would not start");
}

void VideoDecoder::decodeAccessUnit(const uint8_t* avccData, size_t avccSize, bool keyframe) {
    if (!m->sw && m->codec) {
        if (m->hwFailed) {
            m->switchToSoftware("MediaCodec reported an error or unusable output");
        } else if (m->sinceOutput > kStallLimitAccessUnits) {
            m->switchToSoftware("MediaCodec produced no output");
        }
    }
    if (m->sw) {
        m->sw->decodeAccessUnit(avccData, avccSize, keyframe);
        return;
    }
    if (!m->codec) return;
    const auto annexB = avccToAnnexB(avccData, avccSize);
    if (!annexB.empty()) m->queue(annexB.data(), annexB.size());
}

void VideoDecoder::decode(const uint8_t* nalData, size_t nalSize) {
    if (m->sw) {
        m->sw->decode(nalData, nalSize);
        return;
    }
    if (m->codec && nalSize > 0) m->queue(nalData, nalSize);
}

void VideoDecoder::flush() {
    if (m->sw) {
        m->sw->flush();
        return;
    }
    // MediaCodec flush invalidates buffer indices the drain thread may hold;
    // restart the codec instead.
    if (m->codec) {
        m->stopHardware();
        if (!m->startHardware()) m->switchToSoftware("MediaCodec would not restart");
    }
}

} // namespace spyder

#endif // __ANDROID__
