// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// iOS attitude source (🎯T219.1): CoreMotion's sensor-fused device motion,
// the same reading ge's direct host turns into Context::parallax().
// macOS has no CoreMotion device motion; the factory returns nullptr there.

#include "Attitude.h"

#include <TargetConditionals.h>

#if TARGET_OS_IOS
#import <CoreMotion/CoreMotion.h>
#include <spdlog/spdlog.h>
#endif

namespace spyder {

#if TARGET_OS_IOS

namespace {

class AppleAttitudeSource final : public AttitudeSource {
public:
    explicit AppleAttitudeSource(int hz) {
        manager_ = [[CMMotionManager alloc] init];
        manager_.deviceMotionUpdateInterval = 1.0 / double(hz > 0 ? hz : 60);
        [manager_ startDeviceMotionUpdates];
    }
    ~AppleAttitudeSource() override {
        [manager_ stopDeviceMotionUpdates];
        manager_ = nil;
    }

    bool read(float q[4]) override {
        CMDeviceMotion* m = manager_.deviceMotion;
        if (m == nil) return false;
        const CMQuaternion a = m.attitude.quaternion;
        q[0] = float(a.x);
        q[1] = float(a.y);
        q[2] = float(a.z);
        q[3] = float(a.w);
        return true;
    }

private:
    CMMotionManager* manager_ = nil;
};

} // namespace

std::unique_ptr<AttitudeSource> makeAttitudeSource(int hz) {
    CMMotionManager* probe = [[CMMotionManager alloc] init];
    const bool available = probe.deviceMotionAvailable;
    probe = nil;
    if (!available) {
        SPDLOG_INFO("Attitude: CoreMotion device motion unavailable");
        return nullptr;
    }
    return std::make_unique<AppleAttitudeSource>(hz);
}

#else

std::unique_ptr<AttitudeSource> makeAttitudeSource(int /*hz*/) {
    return nullptr;
}

#endif

} // namespace spyder
