// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Oracle for the glass's stream performance attribution (ge 🎯T220): the
// classification rule, the NTP-style clock offset, and the per-second
// accumulator end to end (arrivals, transit baseline, server report,
// replay/GPU cost → label). Run via `make -C player check-perf`.

#include <player/PerfMeter.h>
#include <wire/Protocol.h>

#include <cstdio>
#include <algorithm>
#include <cstdlib>
#include <string>

using namespace spyder::perf;

#define CHECK(cond)                                                            \
    do {                                                                       \
        if (!(cond)) {                                                         \
            std::fprintf(stderr, "check-perf FAIL: %s (%s:%d)\n", #cond,       \
                         __FILE__, __LINE__);                                  \
            std::exit(1);                                                      \
        }                                                                      \
    } while (0)

namespace {

Inputs base() {
    Inputs in;
    in.targetFps = 60;
    in.presentFps = 30;
    in.arrivedFps = 30;
    in.haveServer = true;
    in.serverFps = 60;
    in.serverSendFrac = 0.02;
    in.renderCostMs = 3;
    in.busyFrac = 0.1;
    in.haveTransit = true;
    in.transitExcessMs = 2;
    return in;
}

// Feed one synthetic second into a meter. Frames are emitted by the server
// every 1/serverFps s; `extraTransitMs` delays each arrival on top of a
// fixed 5 ms link; the glass presents `presentEvery`-th arrival.
Second simulateSecond(PerfMeter& m, uint64_t& serverClockUs, double serverFps,
                      double extraTransitMs, double replayMs, double gpuMs,
                      int arrivals, int presents, uint64_t& steadyUs) {
    const uint64_t step = static_cast<uint64_t>(1e6 / serverFps);
    for (int i = 0; i < arrivals; ++i) {
        serverClockUs += step;
        // Player clock runs 250 ms behind the server's.
        const uint64_t arrive = serverClockUs - 250'000 + 5'000 +
                                static_cast<uint64_t>(extraTransitMs * 1000.0);
        m.onArrival(arrive, 20'000, serverClockUs);
    }
    for (int i = 0; i < presents; ++i) {
        steadyUs += 1'000'000 / std::max(presents, 1);
        m.onReplay(1.0, replayMs, 0.2, 0.3, 0, true, steadyUs);
        if (gpuMs > 0) m.onGpu(gpuMs);
    }
    wire::PerfReport r{};
    r.windowUs = 1'000'000;
    r.framesProduced = static_cast<uint32_t>(serverFps);
    r.produceUsAvg = 8'000;
    r.sendUsAvg = 300;
    r.lastSeq = static_cast<uint32_t>(serverClockUs / 1000);
    m.onServerReport(r, serverClockUs - 250'000, steadyUs);
    return m.roll(1.0, steadyUs);
}

} // namespace

int main() {
    // ── classify: one case per label, plus precedence ──
    {
        Inputs in = base();
        in.presentFps = 59;
        CHECK(classify(in).label == Label::Healthy);
    }
    {
        Inputs in = base();
        in.renderCostMs = 25;  // glass needs 25 ms a frame
        in.arrivedFps = 60;
        in.shed = 20;
        CHECK(classify(in).label == Label::PlayerRenderBound);
        in.renderCostMs = 3;
        in.busyFrac = 0.85;
        CHECK(classify(in).label == Label::PlayerRenderBound);
    }
    {
        Inputs in = base();
        in.serverFps = 30;  // server itself made only 30
        CHECK(classify(in).label == Label::ServerBound);
        // ...but if it spent its time blocked on the wire, the network held it.
        in.serverSendFrac = 0.6;
        CHECK(classify(in).label == Label::NetworkBound);
        // A slow server and a slower link: fewer frames arrived than the
        // server made, so the link is the limit (Pixel Tablet, 4 Mbit/s cap,
        // loaded Mac server at 53 fps, 15 arrived).
        in = base();
        in.serverFps = 53;
        in.serverSendFrac = 0.03;
        in.arrivedFps = 15;
        in.presentFps = 7;
        CHECK(classify(in).label == Label::NetworkBound);
        // Low rates: 6 of 7.7 is window-edge noise, not loss.
        in = base();
        in.serverFps = 7.7;
        in.arrivedFps = 6;
        in.presentFps = 6;
        in.serverIntervalMaxMs = 140;
        in.transitExcessMs = 60;
        CHECK(classify(in).label == Label::ServerBound);
        // A server blocked on a congested wire outside its frame sends: low
        // rate, little send time, but an 8 s backlog no server pause explains.
        in = base();
        in.serverFps = 1.8;
        in.serverSendFrac = 0.0;
        in.serverIntervalMaxMs = 847;
        in.arrivedFps = 23.6;
        in.presentFps = 13.8;
        in.transitExcessMs = 8357;
        CHECK(classify(in).label == Label::NetworkBound);
        // A loaded server: 60 fps on average but a 101 ms stall, which
        // matches the glass's 92 ms hole; transit rose too, but the stall
        // explains the missing presents.
        in = base();
        in.serverFps = 64;
        in.arrivedFps = 59;
        in.presentFps = 50;
        in.serverIntervalMaxMs = 101;
        in.presentIntervalMaxMs = 92;
        in.transitExcessMs = 41;
        CHECK(classify(in).label == Label::ServerBound);
        // ...but a glass hole far longer than the server's stall is not it.
        in.presentIntervalMaxMs = 400;
        CHECK(classify(in).label == Label::NetworkBound);
    }
    {
        Inputs in = base();
        in.arrivedFps = 30;  // server 60, only 30 arrived
        CHECK(classify(in).label == Label::NetworkBound);
        in = base();
        in.arrivedFps = 58;
        in.presentFps = 40;
        in.transitExcessMs = 200;  // arriving, but late
        CHECK(classify(in).label == Label::NetworkBound);
    }
    {
        // Player cost wins over a slow network: the glass is the bottleneck.
        Inputs in = base();
        in.arrivedFps = 20;
        in.renderCostMs = 40;
        CHECK(classify(in).label == Label::PlayerRenderBound);
    }
    {
        // Older server (no SP2Z): flat transit → server-bound, rising → network.
        Inputs in = base();
        in.haveServer = false;
        CHECK(classify(in).label == Label::ServerBound);
        in.transitExcessMs = 100;
        CHECK(classify(in).label == Label::NetworkBound);
        in.haveTransit = false;
        CHECK(classify(in).label == Label::Unknown);
    }
    {
        // 🎯T285: the Fold, YourWorld, 2026-12-07: 74 fps presented against
        // 60 (healthy), but a 125 ms hole that a 120 ms server gap explains.
        Inputs in = base();
        in.presentFps = 74;
        in.arrivedFps = 99;
        in.serverFps = 100;
        in.presentIntervalMaxMs = 125;
        in.serverIntervalMaxMs = 120;
        Verdict v = classify(in);
        CHECK(v.label == Label::Healthy);
        CHECK(v.serverStall);
        CHECK(v.stallMs == 120);
        CHECK(v.why.find("server stalled 120 ms") != std::string::npos);
        // The same hole with no server gap is not the server's.
        in.serverIntervalMaxMs = 12;
        v = classify(in);
        CHECK(v.label == Label::Healthy);
        CHECK(!v.serverStall);
        // A server gap that does not cover the glass's hole is not it either.
        in.serverIntervalMaxMs = 60;
        CHECK(!classify(in).serverStall);
        // No visible hitch (40 ms < 50 ms): nothing to attribute.
        in.serverIntervalMaxMs = 45;
        in.presentIntervalMaxMs = 40;
        CHECK(!classify(in).serverStall);
        // No fresh server report: no attribution.
        in = base();
        in.presentFps = 74;
        in.presentIntervalMaxMs = 125;
        in.serverIntervalMaxMs = 120;
        in.haveServer = false;
        CHECK(!classify(in).serverStall);
        // It rides along with other labels too: a render-bound second.
        in.haveServer = true;
        in.presentFps = 30;
        in.renderCostMs = 25;
        v = classify(in);
        CHECK(v.label == Label::PlayerRenderBound);
        CHECK(v.serverStall);
    }
    {
        // Server, arrivals and glass all fine, yet presents are low.
        Inputs in = base();
        in.arrivedFps = 60;
        CHECK(classify(in).label == Label::Unknown);
    }

    // ── ClockSync: the lowest-RTT sample wins; error is RTT/2 ──
    {
        ClockSync c;
        CHECK(!c.valid());
        // True offset +1000 µs (server ahead). Symmetric 10 ms RTT sample:
        c.addSample(0, 6'000, 6'000, 10'000);
        CHECK(c.valid());
        CHECK(c.offsetUs() == 1'000);
        CHECK(c.errorUs() == 5'000);
        // A queued sample (pong held 200 ms downstream) is biased but loses.
        c.addSample(100'000, 106'000, 106'000, 310'000);
        CHECK(c.offsetUs() == 1'000);
        // A tighter sample replaces it.
        c.addSample(500'000, 502'000, 502'500, 503'500);
        CHECK(c.rttUs() == 3'000);
        CHECK(c.offsetUs() == 500);  // within ±1.5 ms of the truth
        // Negative RTT (bad echo) is ignored.
        c.addSample(10, 0, 100, 0);
        CHECK(c.rttUs() == 3'000);
    }

    // ── PerfMeter end to end ──
    {
        PerfMeter m(60);
        uint64_t serverClock = 1'000'000'000;
        uint64_t steady = 5'000'000;
        // Clock sync: true offset +250 ms, 8 ms RTT.
        wire::PerfReport echo{};
        echo.flags = wire::kPerfReportEcho;
        echo.echoPlayerUs = 700'000'000;
        echo.serverRecvUs = 700'000'000 + 250'000 + 4'000;
        echo.serverSendUs = echo.serverRecvUs;
        m.onServerReport(echo, 700'000'000 + 8'000, steady);
        CHECK(m.clock().valid());
        CHECK(m.clock().offsetUs() == 250'000);

        // Healthy second: 60 in, 60 presented, cheap.
        Second s = simulateSecond(m, serverClock, 60, 0, 2, 3, 60, 60, steady);
        CHECK(s.verdict.label == Label::Healthy);
        CHECK(s.haveServer);
        CHECK(s.haveTransit);
        CHECK(s.transitP50Ms > 4.0 && s.transitP50Ms < 6.0);  // 5 ms link, offset applied
        CHECK(s.haveGpu);
        CHECK(s.presentIntervalAvgMs > 16.0 && s.presentIntervalAvgMs < 17.5);

        // Network: the server still makes 60, only 30 arrive, late.
        s = simulateSecond(m, serverClock, 60, 150, 2, 3, 30, 30, steady);
        CHECK(s.verdict.label == Label::NetworkBound);
        CHECK(s.transitExcessMs > 140.0);

        // Player: 60 arrive, the glass needs 30 ms a frame on the GPU.
        s = simulateSecond(m, serverClock, 60, 0, 2, 30, 60, 30, steady);
        CHECK(s.verdict.label == Label::PlayerRenderBound);

        // Server: it produced 25, all arrived promptly and were presented.
        s = simulateSecond(m, serverClock, 25, 0, 2, 3, 25, 25, steady);
        CHECK(s.verdict.label == Label::ServerBound);

        const std::string line = formatLog(s);
        CHECK(line.rfind("perf=server-bound ", 0) == 0);
        CHECK(line.find(" srv=25.0 ") != std::string::npos);
        CHECK(line.find(" stall=") == std::string::npos);
        CHECK(formatOverlay(s).rfind("server-bound\n", 0) == 0);

        // A stalled second prints stall= before why= and on the overlay.
        s.verdict.serverStall = true;
        s.verdict.stallMs = 55;
        const std::string stalled = formatLog(s);
        CHECK(stalled.find(" stall=55ms why=\"") != std::string::npos);
        CHECK(formatOverlay(s).rfind("server-bound (server stall 55 ms)\n", 0) == 0);
    }

    {
        // ge 🎯T224 pacing counts: independent of roll(), reset per take.
        PerfMeter m(60);
        CHECK(m.takePace(1'000'000).windowUs == 0);  // first take starts the window
        for (int i = 0; i < 40; ++i) m.onArrival(1'000'000, 100, 0);
        for (int i = 0; i < 30; ++i) m.onReplay(0, 1, 0, 0, 0, true, 1'100'000 + i * 10'000);
        m.onReplay(0, 1, 0, 0, 10, true, 1'400'000);  // drew one, shed ten
        (void)m.roll(1.0, 1'450'000);                 // the per-second roll leaves pacing alone
        const auto c = m.takePace(1'500'000);
        CHECK(c.windowUs == 500'000);
        CHECK(c.arrived == 40);
        CHECK(c.presented == 31);
        CHECK(c.shed == 10);
        const auto next = m.takePace(2'000'000);
        CHECK(next.windowUs == 500'000);
        CHECK(next.arrived == 0 && next.presented == 0 && next.shed == 0);
        static_assert(sizeof(wire::PerfPing) == 32);
        static_assert(wire::kPerfPingVersion == 2);
    }

    std::printf("check-perf OK\n");
    return 0;
}
