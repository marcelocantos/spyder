// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Glass side of the stream motion sensors (🎯T219.1).
//
// When SessionConfig.sensors asks for the gyroscope or the attitude, and this
// player advertised kStreamFeatMotion, the player sends SP2Q MotionSample at
// SessionConfig.motionHz: the latest gyroscope reading (SDL's gyro sensor,
// the one ge's direct host opens) and the fused attitude (Attitude.h), both
// in the device-hardware frame, with the live display orientation. The game
// server frames and injects them; the glass applies no game semantics.
#pragma once

#include <wire/Protocol.h>

#include <cstdint>
#include <functional>
#include <memory>

namespace spyder {

class AttitudeSource;

// kStreamFeatMotion on a platform with motion sensors (iOS, Android), else 0.
uint32_t motionStreamFeatures();

// Paces sends at a requested rate from a loop that ticks at its own rate
// (display refresh). A tick may send when it is within a quarter period of
// the next due time, so a 60 Hz loop meets a 60 Hz request despite vsync
// jitter, and a faster loop averages the requested rate. After a stall the
// schedule restarts from now instead of bursting to catch up.
class MotionRateGate {
public:
    explicit MotionRateGate(uint16_t hz);
    bool due(uint64_t nowNs);
    uint64_t periodNs() const { return periodNs_; }

private:
    uint64_t periodNs_;
    uint64_t nextNs_ = 0;
    bool started_ = false;
};

class MotionStreamer {
public:
    using Send = std::function<void(const wire::MotionSample&)>;

    // nullptr when the session asked for neither gyroscope nor attitude, or
    // this player does not stream motion (motionStreamFeatures() == 0).
    static std::unique_ptr<MotionStreamer> create(const wire::SessionConfig& cfg);
    ~MotionStreamer();

    bool wantsGyro() const { return wantGyro_; }

    // A gyroscope reading from SDL (device frame, rad/s). Latest wins.
    void onGyro(const float data[3], uint64_t timestampNs);

    // Once per main-loop iteration: sends one sample when the rate gate is
    // due and there is anything to send. `orientation` is the glass's live
    // SDL_DisplayOrientation.
    void tick(uint8_t orientation, uint64_t nowNs, const Send& send);

    uint64_t sent() const { return sent_; }

private:
    MotionStreamer(bool gyro, bool attitude, uint16_t hz);

    bool wantGyro_;
    bool wantAttitude_;
    uint16_t hz_;
    MotionRateGate gate_;
    std::unique_ptr<AttitudeSource> attitude_;
    bool haveGyro_ = false;
    float gyro_[3] = {0.f, 0.f, 0.f};
    uint64_t gyroTs_ = 0;
    uint64_t sent_ = 0;
};

} // namespace spyder
