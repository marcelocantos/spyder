// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T219.1 oracle for the glass side of SP2Q: the rate gate holds the
// requested rate from loops of various refresh rates, the wire layout matches
// ge's server parser, and a session that asks for no motion builds no
// streamer. Run via `make -C player check-motion`.

#include "MotionStream.h"

#include <wire/Protocol.h>

#include <cstddef>
#include <cstdio>
#include <cstdlib>
#include <type_traits>

#define CHECK(cond)                                                          \
    do {                                                                     \
        if (!(cond)) {                                                       \
            std::fprintf(stderr, "check-motion FAIL: %s (%s:%d)\n", #cond,     \
                         __FILE__, __LINE__);                                \
            std::exit(1);                                                    \
        }                                                                    \
    } while (0)

namespace {

constexpr uint64_t kNs = 1000000000ull;

// Sends counted over `seconds` from a loop ticking at `loopHz` with ±jitterNs
// alternating jitter, gate requesting `hz`.
int sendsOver(uint16_t hz, double loopHz, uint64_t jitterNs, int seconds) {
    spyder::MotionRateGate gate(hz);
    const uint64_t step = uint64_t(double(kNs) / loopHz);
    int sends = 0;
    const uint64_t t0 = 5 * kNs;
    for (uint64_t i = 0;; ++i) {
        const uint64_t j = (i % 2) ? jitterNs : 0;
        const uint64_t t = t0 + i * step + j;
        if (t >= t0 + uint64_t(seconds) * kNs) break;
        if (gate.due(t)) ++sends;
    }
    return sends;
}

bool near(int got, int want, int tol) { return got >= want - tol && got <= want + tol; }

} // namespace

int main() {
    using namespace wire;

    // Layout: must match ge's MotionStream parser (protocol-only coupling).
    CHECK(kMotionSampleMagic == 0x53503251u);  // "SP2Q"
    CHECK(sizeof(MotionSample) == 48);
    CHECK(offsetof(MotionSample, gyro) == 16);
    CHECK(offsetof(MotionSample, attitude) == 28);
    CHECK(std::is_trivially_copyable_v<MotionSample>);
    CHECK(kStreamFeatMotion == 16u);
    CHECK(kSensorGyroscope == 2u && kSensorAttitude == 4u);
    CHECK(sizeof(SessionConfig) == 12 && offsetof(SessionConfig, motionHz) == 8);

    // Rate gate: requested rate from 60 / 90 / 120 Hz loops, with vsync
    // jitter; a faster request is capped by the loop.
    CHECK(near(sendsOver(60, 60.0, 300000, 10), 600, 2));
    CHECK(near(sendsOver(60, 90.0, 0, 10), 600, 2));
    CHECK(near(sendsOver(60, 120.0, 200000, 10), 600, 2));
    CHECK(near(sendsOver(30, 60.0, 300000, 10), 300, 2));
    CHECK(near(sendsOver(120, 60.0, 0, 10), 600, 2));
    CHECK(near(sendsOver(0 /* default */, 120.0, 0, 10), 600, 2));

    // A stall does not burst: the next tick sends once, then normal cadence.
    {
        spyder::MotionRateGate gate(60);
        CHECK(gate.due(1 * kNs));
        CHECK(gate.due(3 * kNs));            // after a 2 s stall
        CHECK(!gate.due(3 * kNs + 1000000)); // 1 ms later: not again
    }

    // Session gating (desktop build: no motion sensors → no streamer at all,
    // and the player does not advertise kStreamFeatMotion).
    SessionConfig cfg{};
    cfg.sensors = kSensorAccelerometer;
    CHECK(spyder::MotionStreamer::create(cfg) == nullptr);
    cfg.sensors = kSensorGyroscope | kSensorAttitude;
    CHECK((spyder::motionStreamFeatures() == 0) ==
          (spyder::MotionStreamer::create(cfg) == nullptr));

    std::printf("check-motion OK\n");
    return 0;
}
