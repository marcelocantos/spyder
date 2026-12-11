// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// AudioPlayout — when each streamed audio block should reach the speaker,
// and what to do with a block that cannot make it (ge 🎯T218).
//
// Pure scheduling logic, no SDL: StreamAudio feeds it arrivals, the frames'
// present lag and the output queue, and applies its decisions to the SDL
// audio stream. tools/check-audio-playout.cpp drives it with simulated
// networks.
//
// Every block is due at the speaker at serverUs + D, one playout lag D for
// the stream. D is the earliest lag both media can safely make: for audio, a
// high percentile of recent arrival lags plus a margin and the output path;
// for frames, the same percentile of their arrival lags plus the time to
// replay one and the display's own latency. Both lags include any clock
// offset between the hosts, which cancels.
//
// Frames are held to the same schedule (frameDueUs): a frame is presented
// when it can reach the screen at serverUs + D, not on arrival. Presenting
// on arrival put the frames a jitter margin ahead of their audio on Wi-Fi
// (ge 🎯T218 measurement 2026-12-11: audio trailed its frame by a median
// 38 ms, up to 250 ms). A glass that cannot hold frames (the H.264 path)
// never reports frame arrivals; D then waits for the frames' measured
// present lag instead.
//
// A block's lateness is when it would reach the speaker (now + queue +
// output path) minus when it is due. After a network stall the output runs
// dry and the blocks that then arrive together are late: those more than
// kLateDropSec late are dropped, so the stream returns to its schedule at
// once instead of playing late for seconds while a speed trim catches up.
// More than kMaxConsecutiveDrops late blocks in a row is not a burst but a
// slower network: the playout lag rises at once to fit, and the block plays.
// Small lateness either way is removed by a frequency-ratio trim; a block
// that would play well early gets silence ahead of it.
#pragma once

#include <cstddef>
#include <cstdint>
#include <vector>

namespace spyder {

class AudioPlayout {
public:
    // Seconds of audio the platform holds after the stream queue (device
    // buffers, mixer, DAC), and the display's latency after a present call.
    AudioPlayout(double outputLatencySec, double displayLatencySec);

    void setOutputLatency(double sec) { outputLatencySec_ = sec; }
    double outputLatencySec() const { return outputLatencySec_; }
    double displayLatencySec() const { return displayLatencySec_; }

    // A block stamped serverUs arrived at nowUs (both epoch µs, different
    // hosts' clocks). Updates the arrival window and, at most every
    // kPlayoutLagUpdateUs, the playout lag.
    void noteArrival(uint64_t serverUs, uint64_t nowUs);

    // A frame stamped serverUs was presented at nowUs.
    void notePresent(uint64_t serverUs, uint64_t nowUs);

    // A frame stamped serverUs arrived at arrivalUs and will be held until
    // frameDueUs. Once any frame arrival is noted, D fits the frames'
    // arrival lags instead of their present lag.
    void noteFrameArrival(uint64_t serverUs, uint64_t arrivalUs);

    // When to present the frame stamped serverUs (arrived at arrivalUs) so
    // it reaches the screen with its audio: serverUs + D less the display
    // latency and kPresentAheadSec, held no more than kMaxFrameHoldSec past arrival. 0 (present
    // now) before there is a playout lag.
    uint64_t frameDueUs(uint64_t serverUs, uint64_t arrivalUs) const;

    enum class Action { Play, Drop, PadThenPlay };
    struct Decision {
        Action action = Action::Play;
        bool relagged = false;  // the playout lag rose to fit this block
        double padSec = 0.0;    // silence to queue ahead (PadThenPlay)
        double ratio = 1.0;     // frequency ratio to apply
        double lateSec = 0.0;   // lateness before the action (+ = late)
    };

    // The block stamped serverUs (blockSec long) arrived at nowUs and finds
    // queueSec of audio ahead of it. Call after noteArrival.
    Decision decide(uint64_t serverUs, uint64_t nowUs, double queueSec, double blockSec);

    // Queue a fresh (primed) stream needs ahead of this block: silence to
    // put before it so it plays when due.
    double primeSec(uint64_t serverUs, uint64_t nowUs) const;

    // Forget trim state (stream cleared or restarted). The arrival window
    // and the lags are kept: the network did not change.
    void reset();

    bool havePlayoutLag() const { return havePlayoutLag_; }
    double playoutLagUs() const { return playoutLagUs_; }
    bool haveVideoLag() const { return haveVideoLag_; }
    // serverUs to the frame on screen: present lag + display latency.
    double videoLagUs() const { return videoLagUs_ + displayLatencySec_ * 1e6; }
    double ratio() const { return ratio_; }
    // Arrival lag above the window's earliest packet, ms, at quantile q.
    double arrivalSpreadMs(double q) const;

    // Tuning, exposed for the oracle.
    static constexpr double kMarginSec = 0.010;
    static constexpr double kArrivalPercentile = 0.95;
    static constexpr size_t kArrivalWindow = 200;           // ~2 s of 10 ms blocks
    static constexpr uint64_t kPlayoutLagUpdateUs = 250'000;
    static constexpr double kPlayoutLagAlpha = 0.3;
    static constexpr double kMaxQueueSec = 0.300;
    static constexpr double kLateDropSec = 0.015;
    static constexpr int kMaxConsecutiveDrops = 3;
    static constexpr double kEarlyPadSec = 0.020;
    static constexpr double kTrimGainPerSec = 0.4;
    static constexpr double kTrimIntegralGain = 0.08;
    static constexpr double kMaxTrim = 0.02;
    // The integral term only absorbs clock-rate mismatch between server and
    // glass (well under 0.5%): it integrates only near schedule (the error a
    // 0.3% mismatch leaves under the proportional term alone is ~7.5 ms) and
    // is bounded, so a transient cannot wind it up and overshoot for seconds.
    static constexpr double kMaxIntegralTrim = 0.005;
    static constexpr double kIntegrateWithinSec = 0.010;
    static constexpr double kErrEmaAlpha = 0.1;
    static constexpr double kVideoLagEmaAlpha = 0.05;
    // A frame is presented this early: the swap waits for the next vsync,
    // on average half a refresh later.
    static constexpr double kPresentAheadSec = 0.008;
    // A frame must arrive this long before it is presented (replay time
    // plus kPresentAheadSec) for D to count it as on time.
    static constexpr double kFrameReadySec = 0.004 + kPresentAheadSec;
    static constexpr double kMaxFrameHoldSec = 0.250;

private:
    double dueInSec(uint64_t serverUs, uint64_t nowUs) const;
    static double percentile(std::vector<double> v, double q);

    double outputLatencySec_;
    double displayLatencySec_;

    std::vector<double> arrivalLags_;  // serverUs → arrival, µs
    size_t arrivalPos_ = 0;
    bool havePlayoutLag_ = false;
    double playoutLagUs_ = 0.0;
    uint64_t playoutLagAtUs_ = 0;

    bool haveVideoLag_ = false;
    double videoLagUs_ = 0.0;  // serverUs → present call

    std::vector<double> frameLags_;  // serverUs → frame arrival, µs
    size_t framePos_ = 0;

    int consecutiveDrops_ = 0;
    double errEma_ = 0.0;
    double errInt_ = 0.0;      // ∫lateness dt, s²
    double ratio_ = 1.0;
};

} // namespace spyder
