// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// ge 🎯T218 oracle for the glass's audio playout schedule (AudioPlayout):
// a simulated output device drains the queue in real time (and plays
// silence when it runs dry), packets arrive over simulated networks, and the
// schedule's decisions are applied exactly as StreamAudio applies them.
//
//   - steady network: on schedule, no drops, no trim;
//   - Wi-Fi stalls that release a burst: back on schedule right after each
//     burst instead of playing late for seconds;
//   - frames slower than audio (USB relay): audio waits for the frame on
//     screen, display latency included;
//   - a lasting rise in network lag: a few drops, then the lag re-fits;
//   - server and glass clocks 0.3% apart: the trim holds the schedule and is
//     not left pinned at its limit after a stall;
//   - Wi-Fi jitter with frames held to the schedule (frameDueUs): each
//     frame reaches the screen within ±40 ms of its audio (ge 🎯T218
//     acceptance), where presenting on arrival left audio a jitter margin
//     behind.
//
// Run via `make -C player check-audio-playout`.

#include <player/AudioPlayout.h>

#include <algorithm>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <deque>
#include <functional>
#include <vector>

#define CHECK(cond)                                                              \
    do {                                                                         \
        if (!(cond)) {                                                           \
            std::fprintf(stderr, "check-audio-playout FAIL: %s (%s:%d)\n", #cond, \
                         __FILE__, __LINE__);                                    \
            std::exit(1);                                                        \
        }                                                                        \
    } while (0)

namespace {

using spyder::AudioPlayout;

constexpr double kOut = 0.030;        // output path the schedule is told about
constexpr double kDisplay = 0.017;
constexpr uint64_t kBlockUs = 10'000; // 10 ms blocks, as ge's server sends
constexpr double kBlockSec = 0.010;
constexpr uint64_t kT0 = 1'800'000'000'000'000ull;  // an epoch µs

struct Event {
    uint64_t serverUs;
    double lateSec;  // lateness at arrival (decision input)
    AudioPlayout::Action action;
    bool relagged;
    double ratio;
};

// One simulated glass. arrivalUs(serverUs) gives each block's arrival time
// on the glass clock; presentLagUs is the frames' present lag; consumeRate
// is the device's drain speed relative to the server's real time.
struct Sim {
    AudioPlayout playout{kOut, kDisplay};
    double queueSec = 0.0;  // audio in the stream queue
    uint64_t nowUs = 0;     // device time of the last drain
    bool primed = false;
    double consumeRate = 1.0;
    std::vector<Event> events;

    void drainTo(uint64_t t) {
        if (t <= nowUs) return;
        const double dt = double(t - nowUs) / 1e6;
        queueSec = std::max(0.0, queueSec - dt * playout.ratio() * consumeRate);
        nowUs = t;
    }

    void run(double seconds, const std::function<uint64_t(uint64_t)>& arrivalUs,
             double presentLagMs) {
        const int blocks = int(seconds / kBlockSec);
        // Arrivals in time order (a stall releases blocks together).
        struct Pkt { uint64_t arrive, server; };
        std::vector<Pkt> pkts;
        for (int i = 0; i < blocks; ++i) {
            const uint64_t s = kT0 + uint64_t(i) * kBlockUs;
            pkts.push_back({arrivalUs(s), s});
        }
        std::stable_sort(pkts.begin(), pkts.end(),
                         [](const Pkt& a, const Pkt& b) { return a.arrive < b.arrive; });
        if (nowUs == 0) nowUs = pkts.front().arrive;
        uint64_t nextFrame = kT0;
        for (const Pkt& p : pkts) {
            // Frames every ~16.7 ms, each presented presentLagMs after emit.
            while (nextFrame + uint64_t(presentLagMs * 1e3) <= p.arrive) {
                playout.notePresent(nextFrame, nextFrame + uint64_t(presentLagMs * 1e3));
                nextFrame += 16'667;
            }
            drainTo(p.arrive);
            playout.noteArrival(p.server, p.arrive);
            if (!primed) {
                queueSec = playout.primeSec(p.server, p.arrive);
                primed = true;
            }
            const AudioPlayout::Decision d =
                playout.decide(p.server, p.arrive, queueSec, kBlockSec);
            events.push_back({p.server, d.lateSec, d.action, d.relagged, d.ratio});
            if (d.action == AudioPlayout::Action::Drop) continue;
            if (d.action == AudioPlayout::Action::PadThenPlay) queueSec += d.padSec;
            queueSec += kBlockSec;
        }
    }

    // Events whose block was stamped in [fromSec, toSec) of the run.
    std::vector<Event> between(double fromSec, double toSec) const {
        std::vector<Event> out;
        for (const Event& e : events) {
            const double t = double(e.serverUs - kT0) / 1e6;
            if (t >= fromSec && t < toSec) out.push_back(e);
        }
        return out;
    }
};

int count(const std::vector<Event>& ev, AudioPlayout::Action a) {
    return int(std::count_if(ev.begin(), ev.end(), [a](const Event& e) { return e.action == a; }));
}

double maxAbsLate(const std::vector<Event>& ev) {
    double m = 0.0;
    for (const Event& e : ev)
        if (e.action != AudioPlayout::Action::Drop) m = std::max(m, std::fabs(e.lateSec));
    return m;
}

// Steady LAN: every block 8 ms after its slot, frames 20 ms. Audio cannot
// make the frames' 37 ms on screen (8 + 10 margin + 30 output = 48 ms), so
// it plays at its earliest safe lag, on schedule, untrimmed.
void steady() {
    Sim s;
    s.run(5.0, [](uint64_t t) { return t + 8'000; }, 20.0);
    const auto tail = s.between(2.0, 5.0);
    CHECK(count(tail, AudioPlayout::Action::Drop) == 0);
    CHECK(count(tail, AudioPlayout::Action::PadThenPlay) == 0);
    CHECK(maxAbsLate(tail) < 0.002);
    CHECK(std::fabs(s.playout.ratio() - 1.0) < 0.001);
    CHECK(std::fabs(s.playout.playoutLagUs() - 48'000.0) < 1'500.0);
    std::printf("steady: D=%.1f ms late<=%.2f ms ratio=%.4f\n",
                s.playout.playoutLagUs() / 1e3, maxAbsLate(tail) * 1e3, s.playout.ratio());
}

// Wi-Fi stalls: 8 ms normally, but once a second nothing arrives for 70 ms
// and then everything held arrives at once. The output runs dry during the
// stall; the late head of each burst is dropped and the block after the
// burst is back on schedule, so lateness does not linger.
void stalls() {
    Sim s;
    auto arrive = [](uint64_t t) -> uint64_t {
        const uint64_t base = t + 8'000;
        const uint64_t inSec = (t - kT0) % 1'000'000;
        // Stall window [500, 570) ms of each second, released at 570 ms + 8.
        if (inSec >= 500'000 && inSec < 570'000) return t - inSec + 578'000;
        return base;
    };
    s.run(10.0, arrive, 20.0);
    for (int sec = 3; sec < 10; ++sec) {
        // The burst's blocks: some dropped, never more than the run limit.
        const auto burst = s.between(sec + 0.500, sec + 0.570);
        const int dropped = count(burst, AudioPlayout::Action::Drop);
        CHECK(dropped >= 1);
        CHECK(dropped <= AudioPlayout::kMaxConsecutiveDrops);
        // From 100 ms after the stall to the next one: within one drop
        // threshold of schedule (a whole block is the drop granularity), and
        // the trim is taking the rest out, not adding to it.
        const auto after = s.between(sec + 0.670, sec + 1.490);
        CHECK(count(after, AudioPlayout::Action::Drop) == 0);
        CHECK(maxAbsLate(after) <= AudioPlayout::kLateDropSec + 0.001);
        CHECK(std::fabs(after.back().lateSec) < std::fabs(after.front().lateSec));
    }
    // The trim is not wound up to its limit by the stalls.
    CHECK(std::fabs(s.playout.ratio() - 1.0) < 0.01);
    std::printf("stalls: D=%.1f ms ratio=%.4f drops=%d\n", s.playout.playoutLagUs() / 1e3,
                s.playout.ratio(), count(s.events, AudioPlayout::Action::Drop));
}

// USB relay: audio arrives in 2 ms but frames take 60 ms to present. The
// audio waits for the frame on screen: 60 + 17 ms display latency.
void videoBound() {
    Sim s;
    s.run(8.0, [](uint64_t t) { return t + 2'000; }, 60.0);
    CHECK(std::fabs(s.playout.playoutLagUs() - 77'000.0) < 2'000.0);
    const auto tail = s.between(6.0, 8.0);
    CHECK(count(tail, AudioPlayout::Action::Drop) == 0);
    CHECK(maxAbsLate(tail) < 0.003);
    std::printf("videoBound: D=%.1f ms (video on screen %.1f ms)\n",
                s.playout.playoutLagUs() / 1e3, s.playout.videoLagUs() / 1e3);
}

// The path gets 80 ms slower for good at t = 3 s (relay fallback). A few
// blocks are dropped, then the lag re-fits and audio plays on, not dropped
// block after block.
void lagStep() {
    Sim s;
    s.run(8.0, [](uint64_t t) { return t + (t - kT0 < 3'000'000 ? 8'000 : 88'000); }, 20.0);
    const auto step = s.between(2.9, 4.0);
    const int dropped = count(step, AudioPlayout::Action::Drop);
    CHECK(dropped <= AudioPlayout::kMaxConsecutiveDrops + 1);
    CHECK(std::any_of(step.begin(), step.end(), [](const Event& e) { return e.relagged; }));
    const auto tail = s.between(5.0, 8.0);
    CHECK(count(tail, AudioPlayout::Action::Drop) == 0);
    CHECK(maxAbsLate(tail) <= AudioPlayout::kLateDropSec + 0.001);
    std::printf("lagStep: drops=%d D=%.1f ms\n", dropped, s.playout.playoutLagUs() / 1e3);
}

// The glass drains 0.3% slower than the server's real time. The integral
// trim makes up the rate; the schedule holds and the ratio sits near the
// mismatch, not at the limit.
void clockDrift() {
    Sim s;
    s.consumeRate = 0.997;
    s.run(30.0, [](uint64_t t) { return t + 8'000; }, 20.0);
    const auto tail = s.between(20.0, 30.0);
    CHECK(count(tail, AudioPlayout::Action::Drop) == 0);
    CHECK(maxAbsLate(tail) < 0.004);
    CHECK(s.playout.ratio() > 1.001 && s.playout.ratio() < 1.006);
    std::printf("clockDrift: ratio=%.4f late<=%.2f ms\n", s.playout.ratio(),
                maxAbsLate(tail) * 1e3);
}

// Wi-Fi jitter shaped like the 2026-12-11 ASUS run (arrival spread p50 ≈ 8,
// p90 ≈ 67, p99 ≈ 90 ms). Audio blocks and frames share one ordered
// connection, so arrivals never overtake each other. The glass's loop runs
// every millisecond; frames are replayed when frameDueUs says (or on
// arrival, for the baseline), a present lands on the next vsync, and the
// screen shows it kDisplay later. Each frame's on-screen lag is compared
// with the audio block playing its serverUs.
struct JitterResult {
    double withinShare;  // frames within ±40 ms of their audio
    double medianSkewMs, maxAbsSkewMs;
    int drops, audioBlocks;
    double dMs;
};

JitterResult jitterRun(bool holdFrames) {
    constexpr double kSeconds = 30.0;
    constexpr uint64_t kFrameUs = 16'667;
    constexpr uint64_t kVsyncUs = 16'667;
    constexpr uint64_t kReplayUs = 3'000;
    uint32_t rng = 12345;
    auto uniform = [&rng]() {
        rng = rng * 1664525u + 1013904223u;
        return double(rng >> 8) / double(1u << 24);
    };
    auto jitterUs = [&]() {
        const double u = uniform();
        return uint64_t((u < 0.7 ? uniform() * 15.0 : 15.0 + uniform() * 80.0) * 1e3);
    };
    // Send order: every audio block and frame by serverUs.
    struct Msg { uint64_t serverUs; bool frame; uint64_t arrive = 0; };
    std::vector<Msg> msgs;
    for (uint64_t t = kT0; t < kT0 + uint64_t(kSeconds * 1e6); t += kBlockUs)
        msgs.push_back({t, false});
    for (uint64_t t = kT0; t < kT0 + uint64_t(kSeconds * 1e6); t += kFrameUs)
        msgs.push_back({t, true});
    std::stable_sort(msgs.begin(), msgs.end(),
                     [](const Msg& a, const Msg& b) { return a.serverUs < b.serverUs; });
    uint64_t prev = 0;
    for (Msg& m : msgs) {
        m.arrive = std::max(prev, m.serverUs + 8'000 + jitterUs());
        prev = m.arrive;
    }

    Sim s;
    struct Held { uint64_t serverUs, arrive; };
    std::deque<Held> backlog;
    std::vector<std::pair<uint64_t, double>> audioLag;  // serverUs → speaker lag µs
    std::vector<std::pair<uint64_t, double>> frameLag;  // serverUs → screen lag µs
    size_t next = 0;
    uint64_t busyUntil = 0;  // a present blocks the loop until its vsync
    for (uint64_t now = msgs.front().arrive; next < msgs.size() || !backlog.empty();
         now += 1'000) {
        for (; next < msgs.size() && msgs[next].arrive <= now; ++next) {
            const Msg& m = msgs[next];
            if (m.frame) {
                if (holdFrames) s.playout.noteFrameArrival(m.serverUs, m.arrive);
                backlog.push_back({m.serverUs, m.arrive});
                continue;
            }
            s.drainTo(m.arrive);
            s.playout.noteArrival(m.serverUs, m.arrive);
            if (!s.primed) {
                s.queueSec = s.playout.primeSec(m.serverUs, m.arrive);
                s.primed = true;
            }
            const AudioPlayout::Decision d =
                s.playout.decide(m.serverUs, m.arrive, s.queueSec, kBlockSec);
            s.events.push_back({m.serverUs, d.lateSec, d.action, d.relagged, d.ratio});
            if (d.action == AudioPlayout::Action::Drop) continue;
            if (d.action == AudioPlayout::Action::PadThenPlay) s.queueSec += d.padSec;
            const double speaker = double(m.arrive) + s.queueSec / s.playout.ratio() * 1e6 +
                                   kOut * 1e6;
            audioLag.push_back({m.serverUs, speaker - double(m.serverUs)});
            s.queueSec += kBlockSec;
        }
        if (now < busyUntil || backlog.empty()) continue;
        size_t due = 0;
        while (due < backlog.size() &&
               (!holdFrames ||
                s.playout.frameDueUs(backlog[due].serverUs, backlog[due].arrive) <= now))
            ++due;
        if (due == 0) continue;
        const Held f = backlog[due - 1];  // newest due frame is drawn
        backlog.erase(backlog.begin(), backlog.begin() + long(due));
        const uint64_t ready = now + kReplayUs;
        const uint64_t vsync = (ready / kVsyncUs + 1) * kVsyncUs;
        busyUntil = vsync;
        s.playout.notePresent(f.serverUs, ready);
        frameLag.push_back({f.serverUs, double(vsync) + kDisplay * 1e6 - double(f.serverUs)});
    }

    // Skew per frame after warm-up: its audio block's lag minus its own.
    std::vector<double> skews;
    size_t a = 0;
    for (const auto& [fs, fl] : frameLag) {
        if (fs < kT0 + 5'000'000) continue;
        while (a + 1 < audioLag.size() && audioLag[a + 1].first <= fs) ++a;
        if (audioLag[a].first > fs || fs - audioLag[a].first >= kBlockUs) continue;
        skews.push_back((audioLag[a].second - fl) / 1e3);
    }
    std::vector<double> sorted = skews;
    std::sort(sorted.begin(), sorted.end());
    JitterResult r{};
    for (double k : skews) {
        if (std::fabs(k) <= 40.0) r.withinShare += 1.0;
        r.maxAbsSkewMs = std::max(r.maxAbsSkewMs, std::fabs(k));
    }
    r.withinShare /= double(skews.size());
    r.medianSkewMs = sorted[sorted.size() / 2];
    r.drops = count(s.between(5.0, kSeconds), AudioPlayout::Action::Drop);
    r.audioBlocks = int(s.between(5.0, kSeconds).size());
    r.dMs = s.playout.playoutLagUs() / 1e3;
    return r;
}

void jitterHeld() {
    const JitterResult base = jitterRun(false);
    const JitterResult held = jitterRun(true);
    std::printf("jitter: on arrival within40=%.1f%% median=%.1f max=%.1f ms D=%.1f ms\n",
                base.withinShare * 100, base.medianSkewMs, base.maxAbsSkewMs, base.dMs);
    std::printf("jitter: held      within40=%.1f%% median=%.1f max=%.1f ms D=%.1f ms "
                "drops=%d/%d\n",
                held.withinShare * 100, held.medianSkewMs, held.maxAbsSkewMs, held.dMs,
                held.drops, held.audioBlocks);
    // The baseline reproduces the field failure, so this scenario can tell.
    CHECK(base.withinShare < 0.9);
    CHECK(held.withinShare >= 0.97);
    CHECK(std::fabs(held.medianSkewMs) <= 10.0);
    CHECK(held.drops <= held.audioBlocks / 100);
}

} // namespace

int main() {
    steady();
    stalls();
    videoBound();
    lagStep();
    clockDrift();
    jitterHeld();
    std::printf("check-audio-playout: OK\n");
    return 0;
}
