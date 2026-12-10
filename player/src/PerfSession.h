// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// PerfSession — player_core's one handle on stream performance attribution
// (ge 🎯T220). Owns the PerfMeter, feeds it from the render loop, sends the
// SP2z clock pings, and renders each second as
//   • a suffix on the existing per-second "PlayerFPS: N fps …" log line
//     ("perf=<label> arr=… srv=… transit_p90=… gpu=… why=…"), which spyder
//     retrieves with the device log (`spyder log`, logcat, os_log);
//   • an on-glass overlay when SPYDER_PERF_OVERLAY=1 (Android: the
//     perf_overlay intent extra) — a TextView on Android, the window title
//     on desktop.
//
// Knobs (env; Android maps the intent extras perf_overlay, perf_gpu_load and
// perf_target_fps onto these before native code starts):
//   SPYDER_PERF_OVERLAY=1        show the overlay
//   SPYDER_PERF_TARGET_FPS=<n>   the rate a healthy session presents (60)
//   SPYDER_PERF_GPU_LOAD=<n>     artificial GPU load (PerfGpu.h)
#pragma once

#include <player/PerfMeter.h>
#include <player/PlayerRender.h>
#include <player/PlayerWireBridge.h>

#include <cstdint>
#include <string>
#include <vector>

struct SDL_Window;

namespace spyder {

class PerfSession {
public:
    explicit PerfSession(PlayerWireBridge& wire);

    // Each loop iteration: drain GPU timings, ping twice a second.
    void tick(uint64_t nowSteadyUs);

    // A sokol replay drew (or tried to draw) `drawn`, applying `shed` older
    // packets without drawing.
    void onSokolReplay(uint64_t drawnArrivalSteadyUs, uint64_t replayStartSteadyUs, int shed,
                       bool presented, const PlayerRender::ReplayTiming& t,
                       uint64_t nowSteadyUs);
    // A frame presented on a non-sokol path (sprite runs, H.264 video).
    void onOtherPresent(uint64_t nowSteadyUs);

    // Close the second: returns the PlayerFPS suffix and updates the overlay.
    std::string roll(double windowSec, uint64_t nowSteadyUs, SDL_Window* window);

private:
    PlayerWireBridge& wire_;
    perf::PerfMeter meter_;
    bool overlay_ = false;
    uint64_t lastPingUs_ = 0;
    uint64_t lastDisplayQueryUs_ = 0;
    uint32_t displayMilliHz_ = 0;  // ge 🎯T224, sent with each ping
    std::vector<double> gpuScratch_;
};

// Platform overlay: Android TextView (PerfOverlay_android.cpp); elsewhere
// the window title.
void perfOverlayShow(SDL_Window* window, const std::string& text);

uint64_t perfSteadyNowUs();

} // namespace spyder
