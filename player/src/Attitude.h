// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// The glass's sensor-fused attitude, for ge tilt parallax over the stream
// (🎯T219.1). Same sources ge's direct host uses, so a streamed game sees
// the values it would see running on this device:
//   * iOS     — CMMotionManager.deviceMotion.attitude.quaternion
//               (Attitude_apple.mm);
//   * Android — Sensor.TYPE_GAME_ROTATION_VECTOR, registered by
//               PlayerActivity and read over JNI (Attitude_android.cpp);
//   * desktop / web — none (Attitude_stub.cpp returns nullptr).
#pragma once

#include <memory>

namespace spyder {

class AttitudeSource {
public:
    virtual ~AttitudeSource() = default;
    // Latest attitude as a unit quaternion (x, y, z, w), device-hardware
    // frame. False until the platform has produced a reading.
    virtual bool read(float q[4]) = 0;
};

// Start the platform sensor at about `hz` samples per second. nullptr when
// this platform has no attitude sensor.
std::unique_ptr<AttitudeSource> makeAttitudeSource(int hz);

} // namespace spyder
