// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include "MotionStream.h"

#include "Attitude.h"

#include <spdlog/spdlog.h>

#if defined(__APPLE__)
#include <TargetConditionals.h>
#endif

namespace spyder {

namespace {
constexpr uint64_t kNsPerSecond = 1000000000ull;
}

uint32_t motionStreamFeatures() {
#if defined(__ANDROID__) || (defined(__APPLE__) && TARGET_OS_IOS)
    return wire::kStreamFeatMotion;
#else
    return 0;
#endif
}

MotionRateGate::MotionRateGate(uint16_t hz)
    : periodNs_(kNsPerSecond / (hz > 0 ? hz : wire::kDefaultMotionHz)) {}

bool MotionRateGate::due(uint64_t nowNs) {
    if (!started_) {
        started_ = true;
        nextNs_ = nowNs + periodNs_;
        return true;
    }
    if (nowNs + periodNs_ / 4 < nextNs_) return false;
    nextNs_ += periodNs_;
    if (nextNs_ < nowNs) nextNs_ = nowNs + periodNs_;  // stalled: no burst
    return true;
}

std::unique_ptr<MotionStreamer> MotionStreamer::create(const wire::SessionConfig& cfg) {
    if (motionStreamFeatures() == 0) return nullptr;
    const bool gyro = (cfg.sensors & wire::kSensorGyroscope) != 0;
    const bool attitude = (cfg.sensors & wire::kSensorAttitude) != 0;
    if (!gyro && !attitude) return nullptr;
    const uint16_t hz = cfg.motionHz > 0 ? cfg.motionHz : wire::kDefaultMotionHz;
    return std::unique_ptr<MotionStreamer>(new MotionStreamer(gyro, attitude, hz));
}

MotionStreamer::MotionStreamer(bool gyro, bool attitude, uint16_t hz)
    : wantGyro_(gyro), wantAttitude_(attitude), hz_(hz), gate_(hz) {
    if (wantAttitude_) attitude_ = makeAttitudeSource(hz_);
    SPDLOG_INFO("MotionStreamer: SP2Q at {} Hz (gyro={} attitude={}{})", hz_,
                wantGyro_ ? 1 : 0, wantAttitude_ ? 1 : 0,
                wantAttitude_ && !attitude_ ? ", no attitude sensor" : "");
}

MotionStreamer::~MotionStreamer() = default;

void MotionStreamer::onGyro(const float data[3], uint64_t timestampNs) {
    if (!wantGyro_) return;
    gyro_[0] = data[0];
    gyro_[1] = data[1];
    gyro_[2] = data[2];
    gyroTs_ = timestampNs;
    haveGyro_ = true;
}

void MotionStreamer::tick(uint8_t orientation, uint64_t nowNs, const Send& send) {
    if (!gate_.due(nowNs)) return;
    wire::MotionSample s{};
    s.orientation = orientation;
    s.timestampNs = nowNs;
    if (haveGyro_) {
        s.flags |= wire::kMotionHasGyro;
        s.gyro[0] = gyro_[0];
        s.gyro[1] = gyro_[1];
        s.gyro[2] = gyro_[2];
        if (gyroTs_ != 0) s.timestampNs = gyroTs_;
    }
    if (attitude_ && attitude_->read(s.attitude)) s.flags |= wire::kMotionHasAttitude;
    if (s.flags == 0) return;  // no reading yet
    send(s);
    if (sent_++ == 0) {
        SPDLOG_INFO("MotionStreamer: first SP2Q flags={:#x} orient={} "
                    "gyro=({:.4f},{:.4f},{:.4f}) att=({:.4f},{:.4f},{:.4f},{:.4f})",
                    s.flags, s.orientation, s.gyro[0], s.gyro[1], s.gyro[2],
                    s.attitude[0], s.attitude[1], s.attitude[2], s.attitude[3]);
    }
}

} // namespace spyder
