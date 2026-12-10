// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include "PerfSession.h"

#ifndef SPYDER_PLAYER_NO_SOKOL
#include "PerfGpu.h"
#endif

#include <SDL3/SDL.h>
#include <spdlog/spdlog.h>

#include <chrono>
#include <cstdlib>

namespace spyder {

namespace {

constexpr uint64_t kPingIntervalUs = 500'000;
// The display mode can change (adaptive-refresh panels, a fold moving the
// app to another screen), so the refresh is re-read every few seconds.
constexpr uint64_t kDisplayQueryIntervalUs = 3'000'000;

// The display's refresh in mHz; 0 when SDL does not know it.
uint32_t displayMilliHz() {
    const SDL_DisplayMode* dm = SDL_GetCurrentDisplayMode(SDL_GetPrimaryDisplay());
    if (!dm || dm->refresh_rate <= 0.0f) return 0;
    return static_cast<uint32_t>(dm->refresh_rate * 1000.0f + 0.5f);
}
constexpr double kDefaultTargetFps = 60.0;

double envTargetFps() {
    const char* e = std::getenv("SPYDER_PERF_TARGET_FPS");
    const double v = (e && *e) ? std::atof(e) : 0.0;
    return v > 0.0 ? v : kDefaultTargetFps;
}

bool envOverlay() {
    const char* e = std::getenv("SPYDER_PERF_OVERLAY");
    return e && (e[0] == '1' || e[0] == 't' || e[0] == 'y');
}

} // namespace

uint64_t perfSteadyNowUs() {
    using namespace std::chrono;
    return static_cast<uint64_t>(
        duration_cast<microseconds>(steady_clock::now().time_since_epoch()).count());
}

PerfSession::PerfSession(PlayerWireBridge& wire)
    : wire_(wire), meter_(envTargetFps()), overlay_(envOverlay()) {
    wire_.setPerfMeter(&meter_);
    SPDLOG_INFO("PerfSession: target {:.0f} fps, overlay {}", envTargetFps(),
                overlay_ ? "on" : "off");
}

void PerfSession::tick(uint64_t nowSteadyUs) {
#ifndef SPYDER_PLAYER_NO_SOKOL
    gpuScratch_.clear();
    perfgpu::poll(gpuScratch_);
    for (double ms : gpuScratch_) meter_.onGpu(ms);
#endif
    if (nowSteadyUs - lastPingUs_ >= kPingIntervalUs) {
        lastPingUs_ = nowSteadyUs;
        if (lastDisplayQueryUs_ == 0 ||
            nowSteadyUs - lastDisplayQueryUs_ >= kDisplayQueryIntervalUs) {
            lastDisplayQueryUs_ = nowSteadyUs;
            const uint32_t hz = displayMilliHz();
            if (hz != displayMilliHz_)
                SPDLOG_INFO("PerfSession: display refresh {:.1f} Hz", hz / 1000.0);
            displayMilliHz_ = hz;
        }
        // No-op until the server has sent an SP2Z; carries the ge 🎯T224
        // pacing report (display refresh + presented / shed since last).
        wire_.sendPerfPing(displayMilliHz_);
    }
}

void PerfSession::onSokolReplay(uint64_t drawnArrivalSteadyUs, uint64_t replayStartSteadyUs,
                                int shed, bool presented,
                                const PlayerRender::ReplayTiming& t, uint64_t nowSteadyUs) {
    const double queueWaitMs =
        (drawnArrivalSteadyUs != 0 && replayStartSteadyUs > drawnArrivalSteadyUs)
            ? double(replayStartSteadyUs - drawnArrivalSteadyUs) / 1000.0
            : 0.0;
    meter_.onReplay(queueWaitMs, t.replayMs, t.acquireMs, t.presentMs, shed, presented,
                    nowSteadyUs);
}

void PerfSession::onOtherPresent(uint64_t nowSteadyUs) {
    meter_.onReplay(0, 0, 0, 0, 0, true, nowSteadyUs);
}

std::string PerfSession::roll(double windowSec, uint64_t nowSteadyUs, SDL_Window* window) {
#ifndef SPYDER_PLAYER_NO_SOKOL
    meter_.setGpuMethod(perfgpu::method());
#endif
    const perf::Second s = meter_.roll(windowSec, nowSteadyUs);
    if (overlay_) perfOverlayShow(window, perf::formatOverlay(s));
    return perf::formatLog(s);
}

#ifndef __ANDROID__
// Desktop / iOS / web: the window title (one line). iOS has no visible title;
// the log line is the record there.
void perfOverlayShow(SDL_Window* window, const std::string& text) {
    if (!window) return;
    std::string line;
    line.reserve(text.size());
    for (char c : text) line += (c == '\n') ? std::string(" | ") : std::string(1, c);
    SDL_SetWindowTitle(window, line.c_str());
}
#endif

} // namespace spyder
