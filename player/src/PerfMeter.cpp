// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include <player/PerfMeter.h>

#include <spdlog/fmt/fmt.h>

#include <algorithm>
#include <cmath>
#include <limits>

namespace spyder::perf {

namespace {

// A server report older than this no longer describes the current second.
constexpr uint64_t kServerFreshUs = 2'500'000;
// Baseline transit horizon: per-second minima kept this many seconds.
constexpr size_t kBaselineSeconds = 60;
// Classification thresholds (see classify()).
constexpr double kHealthyFrac = 0.9;
constexpr double kRenderCostFrac = 0.9;
constexpr double kBusyFrac = 0.8;
constexpr double kServerSlowFrac = 0.9;
constexpr double kSendBlockedFrac = 0.3;
constexpr double kArrivalLossFrac = 0.85;
constexpr double kTransitExcessBudgets = 2.0;
constexpr double kArrivalLossMinFrames = 3.0;   // ignore window-edge jitter at low rates
constexpr double kServerStallBudgets = 4.0;     // a server frame gap this long is a stall
constexpr double kStallMatchBudgets = 2.0;      // glass gap no longer than stall + this
constexpr double kHitchBudgets = 3.0;           // a present gap this long is a visible hitch

double percentile(std::vector<double> v, double p) {
    if (v.empty()) return 0.0;
    std::sort(v.begin(), v.end());
    const double idx = p * double(v.size() - 1);
    const size_t lo = static_cast<size_t>(std::floor(idx));
    const size_t hi = std::min(lo + 1, v.size() - 1);
    const double f = idx - double(lo);
    return v[lo] * (1.0 - f) + v[hi] * f;
}

} // namespace

const char* labelName(Label l) {
    switch (l) {
    case Label::Healthy:           return "healthy";
    case Label::NetworkBound:      return "network-bound";
    case Label::PlayerRenderBound: return "player-render-bound";
    case Label::ServerBound:       return "server-bound";
    case Label::Unknown:           return "unknown";
    }
    return "unknown";
}

// ── ClockSync ─────────────────────────────────────────────────────────

void ClockSync::addSample(int64_t t0, int64_t t1, int64_t t2, int64_t t3) {
    const int64_t rtt = (t3 - t0) - (t2 - t1);
    if (rtt < 0) return;  // clock went backwards or a malformed echo
    samples_.push_back({((t1 - t0) + (t2 - t3)) / 2, rtt});
    while (samples_.size() > kSamples) samples_.pop_front();
}

const ClockSync::Sample* ClockSync::best() const {
    const Sample* b = nullptr;
    for (const auto& s : samples_)
        if (!b || s.rtt < b->rtt) b = &s;
    return b;
}

int64_t ClockSync::offsetUs() const { const auto* b = best(); return b ? b->offset : 0; }
int64_t ClockSync::errorUs() const { const auto* b = best(); return b ? b->rtt / 2 : 0; }
int64_t ClockSync::rttUs() const { const auto* b = best(); return b ? b->rtt : 0; }

// ── classify ──────────────────────────────────────────────────────────

Verdict classify(const Inputs& in) {
    const double target = in.targetFps > 0 ? in.targetFps : 60.0;
    const double budgetMs = 1000.0 / target;
    Verdict v;
    // 🎯T285: a matched server stall is reported whatever label wins below.
    const double hitchMs = kHitchBudgets * budgetMs;
    if (in.haveServer && in.presentIntervalMaxMs >= hitchMs &&
        in.serverIntervalMaxMs >= hitchMs &&
        in.presentIntervalMaxMs <= in.serverIntervalMaxMs + kStallMatchBudgets * budgetMs) {
        v.serverStall = true;
        v.stallMs = in.serverIntervalMaxMs;
    }
    if (in.presentFps >= kHealthyFrac * target) {
        v.label = Label::Healthy;
        v.why = fmt::format("presented {:.0f} of {:.0f} fps", in.presentFps, target);
        if (v.serverStall)
            v.why += fmt::format("; server stalled {:.0f} ms (glass's longest gap {:.0f} ms)",
                                 in.serverIntervalMaxMs, in.presentIntervalMaxMs);
        return v;
    }
    if (in.renderCostMs >= kRenderCostFrac * budgetMs || in.busyFrac >= kBusyFrac) {
        v.label = Label::PlayerRenderBound;
        v.why = fmt::format("glass render {:.1f} ms/frame vs {:.1f} ms budget, busy {:.0f}%"
                            " (arrived {:.0f} fps, shed {}, queue {:.1f} ms)",
                            in.renderCostMs, budgetMs, in.busyFrac * 100.0,
                            in.arrivedFps, in.shed, in.queueWaitMs);
        return v;
    }
    if (in.haveServer) {
        // Loss or push-back first: when fewer frames arrive than the server
        // made, the link is the tighter limit even if the server is slow too.
        // The server's window and the glass's second are not aligned, so at
        // low rates a frame or two either way is noise, not loss.
        const bool lost = in.arrivedFps < kArrivalLossFrac * in.serverFps &&
                          in.serverFps - in.arrivedFps >= kArrivalLossMinFrames;
        const bool pushedBack = in.serverSendFrac >= kSendBlockedFrac;
        const bool late = in.haveTransit &&
                          in.transitExcessMs >= kTransitExcessBudgets * budgetMs;
        auto network = [&] {
            v.label = Label::NetworkBound;
            v.why = fmt::format("server {:.0f} fps, arrived {:.0f} fps, server sends {:.0f}%"
                                "{}",
                                in.serverFps, in.arrivedFps, in.serverSendFrac * 100.0,
                                in.haveTransit
                                    ? fmt::format(", transit +{:.0f} ms", in.transitExcessMs)
                                    : std::string());
            return v;
        };
        if (lost || pushedBack) return network();
        // A backlog longer than any pause the server took sits between
        // server and glass: the glass is not waiting on the server, even if
        // the server slowed (a server blocked on a congested wire outside
        // its frame sends reports a low rate with little send time).
        if (in.haveTransit &&
            in.transitExcessMs >= std::max(kTransitExcessBudgets * budgetMs,
                                           in.serverIntervalMaxMs))
            return network();
        if (in.serverFps < kServerSlowFrac * target) {
            v.label = Label::ServerBound;
            v.why = fmt::format("server produced {:.0f} fps (sends {:.0f}% of its time)",
                                in.serverFps, in.serverSendFrac * 100.0);
            return v;
        }
        // A server that made its frames on average but stalled for several
        // frame times (a loaded host) leaves the same holes on the glass.
        if (in.serverIntervalMaxMs >= kServerStallBudgets * budgetMs &&
            in.presentIntervalMaxMs <= in.serverIntervalMaxMs + kStallMatchBudgets * budgetMs) {
            v.label = Label::ServerBound;
            v.why = fmt::format("server stalled {:.0f} ms between frames (glass's longest gap "
                                "{:.0f} ms), {:.0f} fps on average",
                                in.serverIntervalMaxMs, in.presentIntervalMaxMs, in.serverFps);
            return v;
        }
        if (late) return network();
    } else {
        const bool late = in.haveTransit &&
                          in.transitExcessMs >= kTransitExcessBudgets * budgetMs;
        if (late) {
            v.label = Label::NetworkBound;
            v.why = fmt::format("no server report; transit +{:.0f} ms", in.transitExcessMs);
            return v;
        }
        if (in.haveTransit) {
            v.label = Label::ServerBound;
            v.why = fmt::format("no server report; {:.0f} fps arrived with flat transit "
                                "(a constant-rate link limit looks the same)",
                                in.arrivedFps);
            return v;
        }
    }
    v.label = Label::Unknown;
    v.why = fmt::format("presented {:.0f}, arrived {:.0f}{}, longest present gap {:.0f} ms",
                        in.presentFps, in.arrivedFps,
                        in.haveServer ? fmt::format(", server {:.0f}", in.serverFps)
                                      : std::string(", no server report"),
                        in.presentIntervalMaxMs);
    return v;
}

// ── PerfMeter ─────────────────────────────────────────────────────────

void PerfMeter::onArrival(uint64_t arrivalUnixUs, uint64_t bytes, uint64_t serverUs) {
    ++arrived_;
    ++paceArrived_;
    bytes_ += bytes;
    if (serverUs != 0)
        rawTransitMs_.push_back((double(arrivalUnixUs) - double(serverUs)) / 1000.0);
}

void PerfMeter::onServerReport(const wire::PerfReport& r, uint64_t arrivalUnixUs,
                               uint64_t nowSteadyUs) {
    serverSeen_ = true;
    if (r.flags & wire::kPerfReportEcho) {
        clock_.addSample(static_cast<int64_t>(r.echoPlayerUs),
                         static_cast<int64_t>(r.serverRecvUs),
                         static_cast<int64_t>(r.serverSendUs),
                         static_cast<int64_t>(arrivalUnixUs));
    }
    // Every SP2Z carries the last completed window; a ping reply repeats it.
    if (r.windowUs > 0 && (r.lastSeq != server_.lastSeq || r.windowUs != server_.windowUs ||
                           serverAtSteadyUs_ == 0)) {
        server_ = r;
        serverAtSteadyUs_ = nowSteadyUs;
    }
}

void PerfMeter::onReplay(double queueWaitMs, double replayMs, double acquireMs,
                         double presentCallMs, int shed, bool presented,
                         uint64_t nowSteadyUs) {
    ++replays_;
    shed_ += shed;
    paceShed_ += static_cast<uint32_t>(std::max(shed, 0));
    qwSum_ += queueWaitMs;
    qwMax_ = std::max(qwMax_, queueWaitMs);
    replaySum_ += replayMs;
    replayMax_ = std::max(replayMax_, replayMs);
    acqSum_ += acquireMs;
    presSum_ += presentCallMs;
    if (presented) {
        ++presented_;
        ++pacePresented_;
        if (lastPresentUs_ != 0 && nowSteadyUs > lastPresentUs_) {
            const double pi = double(nowSteadyUs - lastPresentUs_) / 1000.0;
            piSum_ += pi;
            piMax_ = std::max(piMax_, pi);
            ++piN_;
        }
        lastPresentUs_ = nowSteadyUs;
    }
}

PerfMeter::PaceCounts PerfMeter::takePace(uint64_t nowSteadyUs) {
    PaceCounts c;
    if (paceStartUs_ != 0 && nowSteadyUs > paceStartUs_) {
        c.windowUs = nowSteadyUs - paceStartUs_;
        c.arrived = paceArrived_;
        c.presented = pacePresented_;
        c.shed = paceShed_;
    }
    paceStartUs_ = nowSteadyUs;
    paceArrived_ = pacePresented_ = paceShed_ = 0;
    return c;
}

void PerfMeter::onGpu(double gpuMs) {
    ++gpuN_;
    gpuSum_ += gpuMs;
    gpuMax_ = std::max(gpuMax_, gpuMs);
}

Second PerfMeter::roll(double windowSec, uint64_t nowSteadyUs) {
    Second s;
    const double w = windowSec > 0 ? windowSec : 1.0;
    s.windowSec = w;
    s.arrived = arrived_;
    s.presented = presented_;
    s.shed = shed_;
    s.arrivedFps = arrived_ / w;
    s.presentFps = presented_ / w;
    s.bytes = bytes_;
    s.mbps = double(bytes_) * 8.0 / 1e6 / w;

    if (!rawTransitMs_.empty()) {
        const double mn = *std::min_element(rawTransitMs_.begin(), rawTransitMs_.end());
        minHistory_.push_back(mn);
        while (minHistory_.size() > kBaselineSeconds) minHistory_.pop_front();
        const double baseline = *std::min_element(minHistory_.begin(), minHistory_.end());
        const double p50 = percentile(rawTransitMs_, 0.5);
        const double p90 = percentile(rawTransitMs_, 0.9);
        s.haveTransit = true;
        s.transitExcessMs = p90 - baseline;
        // Absolute transit needs the clock offset (server − player).
        const double off = clock_.valid() ? double(clock_.offsetUs()) / 1000.0 : 0.0;
        s.transitP50Ms = p50 + off;
        s.transitP90Ms = p90 + off;
    }
    s.haveClock = clock_.valid();
    s.clockErrMs = double(clock_.errorUs()) / 1000.0;
    s.rttMs = double(clock_.rttUs()) / 1000.0;

    if (replays_ > 0) {
        s.queueWaitAvgMs = qwSum_ / replays_;
        s.queueWaitMaxMs = qwMax_;
        s.replayAvgMs = replaySum_ / replays_;
        s.replayMaxMs = replayMax_;
        s.acquireAvgMs = acqSum_ / replays_;
        s.presentCallAvgMs = presSum_ / replays_;
    }
    s.haveGpu = gpuN_ > 0;
    if (gpuN_ > 0) {
        s.gpuAvgMs = gpuSum_ / gpuN_;
        s.gpuMaxMs = gpuMax_;
    }
    s.gpuMethod = gpuMethod_;
    if (piN_ > 0) {
        s.presentIntervalAvgMs = piSum_ / piN_;
        s.presentIntervalMaxMs = piMax_;
    }
    s.busyFrac = std::max(replaySum_, gpuSum_) / (w * 1000.0);

    s.haveServer = serverAtSteadyUs_ != 0 && nowSteadyUs >= serverAtSteadyUs_ &&
                   nowSteadyUs - serverAtSteadyUs_ <= kServerFreshUs;
    double sendFrac = 0;
    if (serverAtSteadyUs_ != 0) {
        const double sw = server_.windowUs / 1e6;
        s.serverFps = sw > 0 ? server_.framesProduced / sw : 0.0;
        s.serverProduceMs = server_.produceUsAvg / 1000.0;
        s.serverSendMs = server_.sendUsAvg / 1000.0;
        s.serverIntervalMaxMs = server_.intervalUsMax / 1000.0;
        s.serverThrottleMs = server_.throttleUs / 1000.0;
        s.serverBytesAvg = server_.bytesAvg;
        sendFrac = sw > 0 ? double(server_.sendUsAvg) * server_.framesProduced / 1e6 / sw : 0.0;
    }

    Inputs in;
    in.targetFps = target_;
    in.presentFps = s.presentFps;
    in.arrivedFps = s.arrivedFps;
    in.haveServer = s.haveServer;
    in.serverFps = s.serverFps;
    in.serverSendFrac = sendFrac;
    // Per presented frame, the glass's own work: CPU replay and GPU run in
    // parallel, so the larger of the two limits the rate.
    const double cpuPerFrame = replays_ > 0 ? replaySum_ / replays_ : 0.0;
    in.renderCostMs = std::max(cpuPerFrame, s.haveGpu ? s.gpuAvgMs : 0.0);
    in.busyFrac = s.busyFrac;
    in.queueWaitMs = s.queueWaitAvgMs;
    in.shed = s.shed;
    in.haveTransit = s.haveTransit;
    in.transitExcessMs = s.transitExcessMs;
    in.presentIntervalMaxMs = s.presentIntervalMaxMs;
    in.serverIntervalMaxMs = s.haveServer ? s.serverIntervalMaxMs : 0.0;
    s.verdict = classify(in);

    arrived_ = presented_ = shed_ = replays_ = 0;
    bytes_ = 0;
    rawTransitMs_.clear();
    qwSum_ = qwMax_ = replaySum_ = replayMax_ = acqSum_ = presSum_ = 0;
    gpuN_ = 0;
    gpuSum_ = gpuMax_ = 0;
    piSum_ = piMax_ = 0;
    piN_ = 0;
    lastSteadyUs_ = nowSteadyUs;
    return s;
}

std::string formatLog(const Second& s) {
    std::string out = fmt::format("perf={} arr={:.1f} mbps={:.2f}", labelName(s.verdict.label),
                                  s.arrivedFps, s.mbps);
    if (s.haveServer) {
        out += fmt::format(" srv={:.1f} srv_prod={:.1f}ms srv_send={:.1f}ms srv_gap_max={:.0f}ms"
                           " srv_bytes={}",
                           s.serverFps, s.serverProduceMs, s.serverSendMs,
                           s.serverIntervalMaxMs, s.serverBytesAvg);
        if (s.serverThrottleMs > 0) out += fmt::format(" srv_throttle={:.0f}ms", s.serverThrottleMs);
    } else {
        out += " srv=n/a";
    }
    if (s.haveTransit) {
        if (s.haveClock)
            out += fmt::format(" transit_p50={:.1f}ms transit_p90={:.1f}ms clk_err={:.1f}ms",
                               s.transitP50Ms, s.transitP90Ms, s.clockErrMs);
        else
            out += " transit=no-clock";
        out += fmt::format(" transit_excess={:.1f}ms", s.transitExcessMs);
    }
    out += fmt::format(" qwait={:.1f}/{:.1f}ms replay={:.1f}/{:.1f}ms acquire={:.1f}ms present={:.1f}ms",
                       s.queueWaitAvgMs, s.queueWaitMaxMs, s.replayAvgMs, s.replayMaxMs,
                       s.acquireAvgMs, s.presentCallAvgMs);
    if (s.haveGpu)
        out += fmt::format(" gpu={:.1f}/{:.1f}ms({})", s.gpuAvgMs, s.gpuMaxMs, s.gpuMethod);
    else
        out += fmt::format(" gpu=n/a({})", s.gpuMethod.empty() ? "none" : s.gpuMethod);
    out += fmt::format(" pint={:.1f}/{:.1f}ms busy={:.0f}% shed={}",
                       s.presentIntervalAvgMs, s.presentIntervalMaxMs, s.busyFrac * 100.0,
                       s.shed);
    if (s.verdict.serverStall) out += fmt::format(" stall={:.0f}ms", s.verdict.stallMs);
    out += fmt::format(" why=\"{}\"", s.verdict.why);
    return out;
}

std::string formatOverlay(const Second& s) {
    std::string out = s.verdict.serverStall
                          ? fmt::format("{} (server stall {:.0f} ms)\n",
                                        labelName(s.verdict.label), s.verdict.stallMs)
                          : fmt::format("{}\n", labelName(s.verdict.label));
    out += fmt::format("present {:.0f}  arrive {:.0f}  server {}\n", s.presentFps,
                       s.arrivedFps,
                       s.haveServer ? fmt::format("{:.0f}", s.serverFps) : std::string("n/a"));
    if (s.haveTransit) {
        if (s.haveClock)
            out += fmt::format("transit {:.0f} ms (±{:.0f}), +{:.0f} over base\n",
                               s.transitP90Ms, s.clockErrMs, s.transitExcessMs);
        else
            out += fmt::format("transit +{:.0f} ms over base\n", s.transitExcessMs);
    }
    out += fmt::format("cpu {:.1f}  gpu {}  queue {:.1f} ms  busy {:.0f}%\n", s.replayAvgMs,
                       s.haveGpu ? fmt::format("{:.1f}", s.gpuAvgMs) : std::string("n/a"),
                       s.queueWaitAvgMs, s.busyFrac * 100.0);
    out += fmt::format("{:.1f} Mbit/s  {}", s.mbps, s.verdict.why);
    return out;
}

} // namespace spyder::perf
