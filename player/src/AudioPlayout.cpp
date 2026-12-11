// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// AudioPlayout — see include/player/AudioPlayout.h (ge 🎯T218).

#include <player/AudioPlayout.h>

#include <algorithm>
#include <cmath>

namespace spyder {

AudioPlayout::AudioPlayout(double outputLatencySec, double displayLatencySec)
    : outputLatencySec_(outputLatencySec), displayLatencySec_(displayLatencySec) {}

void AudioPlayout::noteArrival(uint64_t serverUs, uint64_t nowUs) {
    const double lag = double(nowUs) - double(serverUs);
    if (arrivalLags_.size() < kArrivalWindow) arrivalLags_.push_back(lag);
    else arrivalLags_[arrivalPos_] = lag;
    arrivalPos_ = (arrivalPos_ + 1) % kArrivalWindow;
    if (havePlayoutLag_ && nowUs - playoutLagAtUs_ < kPlayoutLagUpdateUs) return;
    const double audioLag = percentile(arrivalLags_, kArrivalPercentile);
    const double earliest = audioLag + (kMarginSec + outputLatencySec_) * 1e6;
    const double latest = audioLag + (kMaxQueueSec + outputLatencySec_) * 1e6;
    // Frames held to the schedule need D to cover their own arrival; frames
    // presented on arrival can only be waited for.
    double video = 0.0;
    if (!frameLags_.empty())
        video = percentile(frameLags_, kArrivalPercentile) +
                (kFrameReadySec + displayLatencySec_) * 1e6;
    else if (haveVideoLag_)
        video = videoLagUs();
    const double target = std::min(std::max(video, earliest), latest);
    playoutLagUs_ = havePlayoutLag_
                        ? playoutLagUs_ + kPlayoutLagAlpha * (target - playoutLagUs_)
                        : target;
    havePlayoutLag_ = true;
    playoutLagAtUs_ = nowUs;
}

void AudioPlayout::notePresent(uint64_t serverUs, uint64_t nowUs) {
    const double lag = double(nowUs) - double(serverUs);
    if (!haveVideoLag_) {
        videoLagUs_ = lag;
        haveVideoLag_ = true;
    } else {
        videoLagUs_ += kVideoLagEmaAlpha * (lag - videoLagUs_);
    }
}

void AudioPlayout::noteFrameArrival(uint64_t serverUs, uint64_t arrivalUs) {
    const double lag = double(arrivalUs) - double(serverUs);
    if (frameLags_.size() < kArrivalWindow) frameLags_.push_back(lag);
    else frameLags_[framePos_] = lag;
    framePos_ = (framePos_ + 1) % kArrivalWindow;
}

uint64_t AudioPlayout::frameDueUs(uint64_t serverUs, uint64_t arrivalUs) const {
    if (!havePlayoutLag_ || serverUs == 0) return 0;
    const double due = double(serverUs) + playoutLagUs_ -
                       (displayLatencySec_ + kPresentAheadSec) * 1e6;
    const double cap = double(arrivalUs) + kMaxFrameHoldSec * 1e6;
    return uint64_t(std::max(0.0, std::min(due, cap)));
}

double AudioPlayout::percentile(std::vector<double> v, double q) {
    const size_t k = size_t(q * double(v.size() - 1));
    std::nth_element(v.begin(), v.begin() + long(k), v.end());
    return v[k];
}

// Seconds from now until the block stamped serverUs is due at the speaker.
double AudioPlayout::dueInSec(uint64_t serverUs, uint64_t nowUs) const {
    return (double(serverUs) + playoutLagUs_ - double(nowUs)) / 1e6;
}

double AudioPlayout::primeSec(uint64_t serverUs, uint64_t nowUs) const {
    return std::clamp(dueInSec(serverUs, nowUs) - outputLatencySec_, 0.0, kMaxQueueSec);
}

AudioPlayout::Decision AudioPlayout::decide(uint64_t serverUs, uint64_t nowUs,
                                            double queueSec, double blockSec) {
    Decision d;
    // Reaches the speaker at now + queue (at the current speed) + output.
    double late = queueSec / ratio_ + outputLatencySec_ - dueInSec(serverUs, nowUs);
    d.lateSec = late;
    if (late > kLateDropSec && consecutiveDrops_ < kMaxConsecutiveDrops) {
        d.action = Action::Drop;
        ++consecutiveDrops_;
        errEma_ = 0.0;
        d.ratio = ratio_;
        return d;
    }
    consecutiveDrops_ = 0;
    if (late > kLateDropSec) {
        // Late block after block: the network is slower now, not bursting.
        playoutLagUs_ += late * 1e6;
        playoutLagAtUs_ = nowUs;
        late = 0.0;
        d.relagged = true;
    }
    if (late < -kEarlyPadSec) {
        d.action = Action::PadThenPlay;
        d.padSec = std::min(-late, kMaxQueueSec);
        errEma_ = 0.0;
    } else {
        errEma_ += kErrEmaAlpha * (late - errEma_);
        const double intLimit = kMaxIntegralTrim / kTrimIntegralGain;
        if (std::fabs(late) <= kIntegrateWithinSec)
            errInt_ = std::clamp(errInt_ + late * blockSec, -intLimit, intLimit);
        ratio_ = 1.0 + std::clamp(errEma_ * kTrimGainPerSec + errInt_ * kTrimIntegralGain,
                                  -kMaxTrim, kMaxTrim);
    }
    d.ratio = ratio_;
    return d;
}

void AudioPlayout::reset() {
    consecutiveDrops_ = 0;
    errEma_ = 0.0;
    errInt_ = 0.0;
    ratio_ = 1.0;
}

double AudioPlayout::arrivalSpreadMs(double q) const {
    if (arrivalLags_.empty()) return 0.0;
    std::vector<double> v = arrivalLags_;
    std::sort(v.begin(), v.end());
    return (v[size_t(q * double(v.size() - 1))] - v.front()) / 1e3;
}

} // namespace spyder
