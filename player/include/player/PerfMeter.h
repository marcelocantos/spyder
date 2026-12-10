// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// PerfMeter — the glass half of stream performance attribution (ge 🎯T220).
//
// For each second of a streamed session the player records, per frame:
//   arrival time and bytes   (PlayerWireBridge, when the SP2S packet is read
//                             off the wire; pigeon stamps it in its reader)
//   network transit          arrival − the server's emit time (SP2F serverUs),
//                             corrected by an NTP-style clock offset from
//                             SP2z/SP2Z ping exchanges (error ≤ best RTT / 2)
//   queue wait               arrival → the start of the replay that drew it
//   replay CPU time          SokolReplay of the packet(s), excluding the
//                             swapchain acquire and present (reported apart)
//   GPU time                 GpuTimer (Metal command buffers, Vulkan
//                             timestamps, GL timer queries) when available
//   present interval         between successive presents
// and takes the server's own production rate from SP2Z. From these it labels
// the second (classify() below documents the rule):
//   healthy | network-bound | player-render-bound | server-bound | unknown
//
// Main-thread only (the wire pump and the render loop share that thread).
#pragma once

#include <wire/Protocol.h>

#include <cstdint>
#include <deque>
#include <string>
#include <vector>

namespace spyder::perf {

enum class Label { Healthy, NetworkBound, PlayerRenderBound, ServerBound, Unknown };
const char* labelName(Label);

// ── Clock offset (server − player) from ping exchanges ────────────────
// Each sample: t0 player send, t1 server receive, t2 server send, t3 player
// receive (unix µs). offset = ((t1 − t0) + (t2 − t3)) / 2, rtt = (t3 − t0) −
// (t2 − t1). The sample with the lowest RTT among the last kSamples is used,
// because queueing delay (the pong waits behind frame data on the same
// ordered stream) inflates RTT and biases the offset by at most RTT / 2.
// The window is long (a minute at two pings a second) so one quiet moment
// keeps the estimate tight through a congested stretch, when every pong is
// queued behind frame data; clock drift over a minute is ppm-level.
class ClockSync {
public:
    static constexpr size_t kSamples = 120;
    void addSample(int64_t t0, int64_t t1, int64_t t2, int64_t t3);
    bool valid() const { return !samples_.empty(); }
    int64_t offsetUs() const;   // server clock − player clock
    int64_t errorUs() const;    // bound: best RTT / 2
    int64_t rttUs() const;      // best RTT
private:
    struct Sample { int64_t offset; int64_t rtt; };
    std::deque<Sample> samples_;
    const Sample* best() const;
};

// ── Classification ────────────────────────────────────────────────────
struct Inputs {
    double targetFps = 60.0;     // the rate a healthy session presents at
    double presentFps = 0.0;     // frames the glass presented
    double arrivedFps = 0.0;     // frames that arrived off the wire
    bool haveServer = false;     // a fresh SP2Z covers this second
    double serverFps = 0.0;      // frames the server produced
    double serverSendFrac = 0.0; // share of the server's second blocked on wire sends
    double renderCostMs = 0.0;   // per presented frame: max(replay CPU, GPU)
    double busyFrac = 0.0;       // max(Σ replay CPU, Σ GPU) / window
    double queueWaitMs = 0.0;    // mean arrival → replay start
    int shed = 0;                // packets applied without drawing (backlog cap)
    bool haveTransit = false;
    double transitExcessMs = 0.0; // p90 transit − the session's baseline transit
    double presentIntervalMaxMs = 0.0; // glass's longest gap between presents
    double serverIntervalMaxMs = 0.0;  // server's longest gap between frames
};

struct Verdict {
    Label label = Label::Unknown;
    std::string why;
    // A short server stall the glass felt, reported whatever the label
    // (🎯T285): the glass's longest present gap was a visible hitch and the
    // server's longest frame gap explains it. A second can present enough
    // frames on average to be healthy and still show this jitter.
    bool serverStall = false;
    double stallMs = 0.0;  // the server's frame gap that explains the hitch
};

// The rule, in order (budget = 1000 / targetFps ms):
//  1. healthy             presentFps ≥ 0.9 × target.
//  2. player-render-bound the glass's own render work fills the frame:
//                         renderCostMs ≥ 0.9 × budget, or busyFrac ≥ 0.8.
//  3. network-bound       frames were lost or held between server and glass:
//                         arrivals < 0.85 × server rate (and ≥ 3 frames
//                         short: the windows are not aligned), or server
//                         sends blocked ≥ 30 % of its second. Checked before
//                         the server, because when fewer frames arrive than
//                         the server made, the link is the tighter limit.
//                         Also network-bound: transit p90 rose above the
//                         baseline by ≥ 2 × budget and by more than the
//                         server's longest frame gap (a backlog no server
//                         pause explains).
//  4. server-bound        the server itself produced < 0.9 × target, or it
//                         stalled: its longest frame gap ≥ 4 × budget and
//                         the glass's longest present gap is no more than
//                         that + 2 × budget (the stall explains the holes).
//     network-bound       otherwise, if transit p90 rose ≥ 2 × budget above
//                         the session's baseline (frames arrive, but late).
//  5. no SP2Z (older server): arrivals with flat transit → server-bound
//                         (cannot be told from a constant-rate link limit);
//                         otherwise unknown.
//  6. unknown             none of the above explains the shortfall.
//
// Independently of the label, serverStall is set when the glass's longest
// present gap is a visible hitch (≥ 3 × budget, 50 ms at 60 fps), the
// server's longest frame gap is too, and the glass gap is no more than the
// server gap + 2 × budget. A hitch the server gap does not explain is not
// attributed to the server.
Verdict classify(const Inputs&);

// ── Per-second accumulator ────────────────────────────────────────────
struct Second {
    double windowSec = 0;
    int arrived = 0, presented = 0, shed = 0;
    double arrivedFps = 0, presentFps = 0;
    uint64_t bytes = 0;
    double mbps = 0;
    bool haveTransit = false;
    double transitP50Ms = 0, transitP90Ms = 0, transitExcessMs = 0;
    bool haveClock = false;
    double clockErrMs = 0, rttMs = 0;
    double queueWaitAvgMs = 0, queueWaitMaxMs = 0;
    double replayAvgMs = 0, replayMaxMs = 0;
    double acquireAvgMs = 0, presentCallAvgMs = 0;
    bool haveGpu = false;
    double gpuAvgMs = 0, gpuMaxMs = 0;
    std::string gpuMethod;
    double presentIntervalAvgMs = 0, presentIntervalMaxMs = 0;
    double busyFrac = 0;
    bool haveServer = false;
    double serverFps = 0, serverProduceMs = 0, serverSendMs = 0;
    double serverIntervalMaxMs = 0, serverThrottleMs = 0;
    uint32_t serverBytesAvg = 0;
    Verdict verdict;
};

class PerfMeter {
public:
    explicit PerfMeter(double targetFps = 60.0) : target_(targetFps) {}

    // Wire side (PlayerWireBridge::pump).
    void onArrival(uint64_t arrivalUnixUs, uint64_t bytes, uint64_t serverUs);
    void onServerReport(const wire::PerfReport& r, uint64_t arrivalUnixUs,
                        uint64_t nowSteadyUs);

    // Render side (player_core loop).
    void onReplay(double queueWaitMs, double replayMs, double acquireMs,
                  double presentCallMs, int shed, bool presented, uint64_t nowSteadyUs);
    void onGpu(double gpuMs);
    void setGpuMethod(const char* m) { gpuMethod_ = m ? m : ""; }

    // Close the window [start, now]; fills `out` and resets.
    Second roll(double windowSec, uint64_t nowSteadyUs);

    const ClockSync& clock() const { return clock_; }
    bool serverSeen() const { return serverSeen_; }

    // ge 🎯T224 pacing report: frames that arrived, were presented and were
    // shed since the previous takePace(), and the span that covers. The
    // server paces its frame rate to these (SP2z v2). Independent of roll().
    struct PaceCounts {
        uint64_t windowUs = 0;
        uint32_t arrived = 0, presented = 0, shed = 0;
    };
    PaceCounts takePace(uint64_t nowSteadyUs);

private:
    double target_;
    ClockSync clock_;
    bool serverSeen_ = false;
    wire::PerfReport server_{};
    uint64_t serverAtSteadyUs_ = 0;
    uint64_t lastSteadyUs_ = 0;

    // window
    int arrived_ = 0, presented_ = 0, shed_ = 0, replays_ = 0;
    uint64_t bytes_ = 0;
    std::vector<double> rawTransitMs_;  // arrival − serverUs (no offset)
    double qwSum_ = 0, qwMax_ = 0;
    double replaySum_ = 0, replayMax_ = 0;
    double acqSum_ = 0, presSum_ = 0;
    int gpuN_ = 0;
    double gpuSum_ = 0, gpuMax_ = 0;
    std::string gpuMethod_;
    uint64_t lastPresentUs_ = 0;
    double piSum_ = 0, piMax_ = 0;
    int piN_ = 0;
    // Pacing window (takePace).
    uint64_t paceStartUs_ = 0;
    uint32_t paceArrived_ = 0, pacePresented_ = 0, paceShed_ = 0;
    // Baseline raw transit: per-second minima over the last 60 s.
    std::deque<double> minHistory_;
};

// "perf=<label> arr=… srv=… …" — appended to the PlayerFPS log line.
std::string formatLog(const Second&);
// A few short lines for the on-glass overlay.
std::string formatOverlay(const Second&);

} // namespace spyder::perf
