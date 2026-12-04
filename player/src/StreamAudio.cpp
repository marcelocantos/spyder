// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// StreamAudio — plays a ge stream server's game audio on the glass (ge 🎯T218).
// See include/player/StreamAudio.h for the sync model.

#include <player/StreamAudio.h>

#include <player/audio.h>
#include <wire/Protocol.h>

#include <SDL3/SDL.h>
#include <opus.h>
#include <spdlog/spdlog.h>

#include <algorithm>
#include <chrono>
#include <cmath>
#include <cstddef>
#include <cstring>
#include <deque>
#include <vector>

namespace spyder {

namespace {

// Jitter target before any frame timing is known (H.264 rung, or audio that
// arrives before the first frame).
constexpr double kDefaultQueueSec = 0.060;
// Floor on the queue whatever the video lag: absorbs Wi-Fi delivery jitter.
// Kept small because every millisecond here is audio played after its frame
// when the frames themselves arrive fast (a 30 ms floor put tiltbuggy's
// pulses ~50 ms behind their flash on a LAN path); underruns are counted in
// the stats line so the trade is visible.
constexpr double kMinQueueSec = 0.015;
// Cap: never hold more than this much audio, whatever the video does.
constexpr double kMaxQueueSec = 0.300;
// Errors beyond this are fixed at once (drop a packet / insert silence);
// smaller ones by the frequency-ratio trim.
constexpr double kHardErrorSec = 0.080;
constexpr double kTrimGainPerSec = 0.4;   // ratio change per second of error
constexpr double kMaxTrim = 0.02;         // ±2% speed at most
constexpr double kErrEmaAlpha = 0.1;
constexpr double kVideoLagEmaAlpha = 0.05;
// Output latency beyond the stream queue: two device buffers plus the
// platform mixer / DAC path (estimates; see the 🎯T218 measurement notes).
#if defined(SPYDER_ANDROID)
constexpr double kPlatformOutputSec = 0.020;
#else
constexpr double kPlatformOutputSec = 0.010;
#endif
constexpr int kDeviceBuffersAhead = 2;
constexpr const char* kDeviceSampleFramesHint = "256";
constexpr uint64_t kStatsIntervalUs = 2'000'000;
// Largest Opus frame (120 ms at 48 kHz) per channel.
constexpr int kMaxOpusFrameSamples = 5760;

// A/V probe: a burst after a stretch of near-silence (tiltbuggy AV_PULSE,
// or any game click) logs its playout time and the frames presented around
// it, so audio/video offset can be measured from logs alone.
constexpr float kQuietRms = 0.003f;
constexpr double kQuietBeforeOnsetSec = 0.3;
constexpr float kOnsetLevel = 0.05f;
constexpr uint64_t kProbeWindowUs = 100'000;
constexpr size_t kPresentRing = 32;

uint64_t epochUs() {
    using namespace std::chrono;
    return static_cast<uint64_t>(
        duration_cast<microseconds>(system_clock::now().time_since_epoch()).count());
}

bool validRate(uint32_t r) {
    return r == 8000 || r == 12000 || r == 16000 || r == 24000 || r == 48000;
}

} // namespace

struct StreamAudio::Impl {
    OpusDecoder* dec = nullptr;
    wire::AudioStreamConfig cfg{};
    bool haveCfg = false;

    SDL_AudioStream* stream = nullptr;
    SDL_AudioDeviceID dev = 0;
    audio::Registration reg;
    bool audioInit = false;
    bool deviceFailed = false;
    double outputLatencySec = 0.0;

    std::vector<float> pcm;
    bool primed = false;
    bool haveSeq = false;
    uint32_t nextSeq = 0;
    double errEma = 0.0;
    double ratio = 1.0;

    bool backgrounded = false;
    bool focusLost = false;

    bool haveVideoLag = false;
    double videoLagUs = 0.0;
    struct Present { uint32_t seq; uint64_t serverUs; uint64_t presentUs; };
    std::deque<Present> presents;

    // Probe.
    double quietSec = 0.0;
    uint64_t probeFromUs = 0, probeToUs = 0;
    int pulses = 0;

    // Stats window.
    uint64_t statsStartUs = 0;
    int nPackets = 0, drops = 0, fills = 0, resets = 0;
    int underruns = 0;  // packets that found the output queue empty
    double queueSumMs = 0, targetSumMs = 0, audioLagSumMs = 0;
    double skewSumMs = 0, skewMinMs = 1e9, skewMaxMs = -1e9;
    int nSkew = 0;
    float peak = 0.0f;  // loudest decoded sample in the window: proves audio, not silence

    ~Impl() { shutdown(); }

    // Release the output before SDL's audio subsystem goes away. SDL_Quit
    // (or the last SDL_QuitSubSystem(SDL_INIT_AUDIO)) frees every audio
    // stream itself, so once audio is down the handle is dangling: drop it
    // without touching SDL. Idempotent.
    void shutdown() {
        reg = {};
        const bool audioUp = SDL_WasInit(SDL_INIT_AUDIO) != 0;
        if (stream && audioUp) SDL_DestroyAudioStream(stream);
        stream = nullptr;
        dev = 0;
        if (dec) opus_decoder_destroy(dec);
        dec = nullptr;
        haveCfg = false;
        if (audioInit && audioUp) SDL_QuitSubSystem(SDL_INIT_AUDIO);
        audioInit = false;
        deviceFailed = true;  // no reopen after shutdown
    }

    double bytesPerSec() const {
        return double(cfg.sampleRate) * cfg.channels * sizeof(float);
    }
    double queuedSec() const {
        const int q = stream ? SDL_GetAudioStreamQueued(stream) : 0;
        return q > 0 ? double(q) / bytesPerSec() : 0.0;
    }
    double desiredQueueSec(uint64_t serverUs, uint64_t nowUs) const {
        if (!haveVideoLag) return kDefaultQueueSec;
        // Play this block at serverUs + videoLag: what remains after the
        // output path is the queue to hold now.
        const double playAtUs = double(serverUs) + videoLagUs;
        const double q = (playAtUs - double(nowUs)) / 1e6 - outputLatencySec;
        return std::clamp(q, kMinQueueSec, kMaxQueueSec);
    }

    void putSilence(double sec) {
        if (sec <= 0.0 || !stream) return;
        const size_t samples = size_t(sec * cfg.sampleRate) * cfg.channels;
        std::vector<float> z(samples, 0.0f);
        SDL_PutAudioStreamData(stream, z.data(), int(z.size() * sizeof(float)));
    }

    void rebuffer(const char* why) {
        if (dec) opus_decoder_ctl(dec, OPUS_RESET_STATE);
        if (stream) {
            SDL_ClearAudioStream(stream);
            SDL_SetAudioStreamFrequencyRatio(stream, 1.0f);
        }
        primed = false;
        haveSeq = false;
        errEma = 0.0;
        ratio = 1.0;
        quietSec = 0.0;
        ++resets;
        SPDLOG_INFO("StreamAudio: rebuffer ({})", why);
    }

    bool ensureDevice() {
        if (stream) return true;
        if (deviceFailed) return false;
        if (!SDL_InitSubSystem(SDL_INIT_AUDIO)) {
            SPDLOG_WARN("StreamAudio: SDL audio init failed: {} — game audio muted",
                        SDL_GetError());
            deviceFailed = true;
            return false;
        }
        audioInit = true;
        // Small device buffers: every buffer of output latency is latency
        // the game's audio carries on top of the network (unless the
        // embedding app chose its own size).
        if (!SDL_GetHint(SDL_HINT_AUDIO_DEVICE_SAMPLE_FRAMES))
            SDL_SetHint(SDL_HINT_AUDIO_DEVICE_SAMPLE_FRAMES, kDeviceSampleFramesHint);
        const SDL_AudioSpec spec{SDL_AUDIO_F32, int(cfg.channels), int(cfg.sampleRate)};
        stream = SDL_OpenAudioDeviceStream(SDL_AUDIO_DEVICE_DEFAULT_PLAYBACK, &spec,
                                           nullptr, nullptr);
        if (!stream) {
            SPDLOG_WARN("StreamAudio: no audio output: {} — game audio muted",
                        SDL_GetError());
            deviceFailed = true;
            return false;
        }
        dev = SDL_GetAudioStreamDevice(stream);
        reg = audio::registerDevice(dev);  // background / focus loss pause it
        if (audio::state() == audio::FocusState::Active) SDL_ResumeAudioDevice(dev);
        SDL_AudioSpec devSpec{};
        int devFrames = 0;
        if (SDL_GetAudioDeviceFormat(dev, &devSpec, &devFrames) && devSpec.freq > 0)
            outputLatencySec = double(kDeviceBuffersAhead) * devFrames / devSpec.freq +
                               kPlatformOutputSec;
        else
            outputLatencySec = kPlatformOutputSec;
        SPDLOG_INFO("StreamAudio: output on '{}' ({} Hz x{}, {} frames/buffer, "
                    "output latency est {:.1f} ms)",
                    SDL_GetAudioDeviceName(dev) ? SDL_GetAudioDeviceName(dev) : "?",
                    devSpec.freq, devSpec.channels, devFrames, outputLatencySec * 1e3);
        return true;
    }

    void onConfig(const uint8_t* body, size_t n) {
        wire::AudioStreamConfig c{};
        std::memcpy(&c, body, std::min(n, sizeof(c)));
        if (c.codec != wire::kAudioCodecOpus || c.channels < 1 || c.channels > 2 ||
            !validRate(c.sampleRate)) {
            SPDLOG_WARN("StreamAudio: unsupported stream (codec={} ch={} rate={}) — muted",
                        c.codec, c.channels, c.sampleRate);
            haveCfg = false;
            return;
        }
        const bool changed = !haveCfg || c.channels != cfg.channels ||
                             c.sampleRate != cfg.sampleRate;
        cfg = c;
        haveCfg = true;
        if (changed) {
            if (dec) opus_decoder_destroy(dec);
            int err = 0;
            dec = opus_decoder_create(int(cfg.sampleRate), cfg.channels, &err);
            if (!dec || err != OPUS_OK) {
                SPDLOG_WARN("StreamAudio: opus_decoder_create: {}", opus_strerror(err));
                dec = nullptr;
                haveCfg = false;
                return;
            }
            pcm.assign(size_t(kMaxOpusFrameSamples) * cfg.channels, 0.0f);
            if (stream) {
                SDL_DestroyAudioStream(stream);
                stream = nullptr;
                reg = {};
            }
        }
        rebuffer("stream config");
        SPDLOG_INFO("StreamAudio: stream Opus {} Hz x{} {} samples/packet {} kb/s",
                    cfg.sampleRate, cfg.channels, cfg.frameSamples, cfg.bitrate / 1000);
    }

    void probe(const wire::AudioPacketHeader& h, int frames, double queueSec,
               uint64_t nowUs) {
        const int ch = cfg.channels;
        double sumSq = 0.0;
        int onset = -1;
        for (int f = 0; f < frames; ++f) {
            for (int c = 0; c < ch; ++c) {
                const float s = pcm[size_t(f) * ch + c];
                sumSq += double(s) * s;
                peak = std::max(peak, std::fabs(s));
                if (onset < 0 && std::fabs(s) >= kOnsetLevel) onset = f;
            }
        }
        const double rms = std::sqrt(sumSq / std::max(1, frames * ch));
        const double blockSec = double(frames) / cfg.sampleRate;
        if (onset >= 0 && quietSec >= kQuietBeforeOnsetSec) {
            const uint64_t onsetServerUs =
                h.serverUs + uint64_t(double(onset) * 1e6 / cfg.sampleRate);
            const double playoutUs = double(nowUs) +
                (queueSec + double(onset) / cfg.sampleRate) / ratio * 1e6 +
                outputLatencySec * 1e6;
            ++pulses;
            SPDLOG_INFO("AVSYNC onset n={} server_us={} playout_us={:.0f} "
                        "audio_lag_ms={:.1f} video_lag_ms={:.1f} queue_ms={:.1f} "
                        "out_est_ms={:.1f} frame_seq={}",
                        pulses, onsetServerUs, playoutUs,
                        (playoutUs - double(onsetServerUs)) / 1e3,
                        haveVideoLag ? videoLagUs / 1e3 : -1.0, queueSec * 1e3,
                        outputLatencySec * 1e3, h.frameSeq);
            probeFromUs = onsetServerUs - kProbeWindowUs;
            probeToUs = onsetServerUs + kProbeWindowUs;
            for (const auto& p : presents)
                if (p.serverUs >= probeFromUs && p.serverUs <= probeToUs)
                    SPDLOG_INFO("AVSYNC present seq={} server_us={} present_us={}",
                                p.seq, p.serverUs, p.presentUs);
        }
        if (rms < kQuietRms) quietSec += blockSec;
        else quietSec = 0.0;
    }

    void flushStats(uint64_t nowUs) {
        if (statsStartUs == 0) statsStartUs = nowUs;
        if (nowUs - statsStartUs < kStatsIntervalUs) return;
        if (nPackets > 0) {
            SPDLOG_INFO("StreamAudio: pkts={} queue={:.1f}ms target={:.1f}ms "
                        "audio_lag={:.1f}ms video_lag={} av_skew avg={} min={} max={} "
                        "ratio={:.4f} drops={} fills={} underruns={} rebuffers={} peak={:.3f}",
                        nPackets, queueSumMs / nPackets, targetSumMs / nPackets,
                        audioLagSumMs / nPackets,
                        haveVideoLag ? fmt::format("{:.1f}ms", videoLagUs / 1e3) : "n/a",
                        nSkew ? fmt::format("{:.1f}ms", skewSumMs / nSkew) : "n/a",
                        nSkew ? fmt::format("{:.1f}ms", skewMinMs) : "n/a",
                        nSkew ? fmt::format("{:.1f}ms", skewMaxMs) : "n/a",
                        ratio, drops, fills, underruns, resets, peak);
        }
        statsStartUs = nowUs;
        nPackets = drops = fills = resets = nSkew = underruns = 0;
        peak = 0.0f;
        queueSumMs = targetSumMs = audioLagSumMs = skewSumMs = 0;
        skewMinMs = 1e9;
        skewMaxMs = -1e9;
    }

    void onData(const wire::AudioPacketHeader& h, const uint8_t* body, size_t n) {
        if (!haveCfg || !dec || !ensureDevice()) return;
        // Silenced on the glass: drop; the resume rebuffers from live audio.
        if (backgrounded || focusLost) return;
        if ((h.flags & wire::kAudioFlagDiscontinuity) && primed)
            rebuffer("server discontinuity");
        else if (haveSeq && h.seq != nextSeq)
            rebuffer("packet gap");
        haveSeq = true;
        nextSeq = h.seq + 1;

        const int frames = opus_decode_float(dec, body, int(n), pcm.data(),
                                             kMaxOpusFrameSamples, 0);
        if (frames <= 0) {
            SPDLOG_WARN("StreamAudio: opus_decode_float: {}", opus_strerror(frames));
            return;
        }
        const uint64_t nowUs = epochUs();
        const double desired = desiredQueueSec(h.serverUs, nowUs);
        if (!primed) {
            SDL_ClearAudioStream(stream);
            putSilence(desired);
            primed = true;
        }
        const double queue = queuedSec();
        if (queue <= 0.0) ++underruns;
        const double err = queue - desired;
        bool drop = false;
        if (err > kHardErrorSec) {
            drop = true;  // too much queued: skip this block
            ++drops;
            errEma = 0.0;
        } else if (err < -kHardErrorSec) {
            putSilence(-err);  // starved or behind the frames: pad
            ++fills;
            errEma = 0.0;
        } else {
            errEma += kErrEmaAlpha * (err - errEma);
            ratio = 1.0 + std::clamp(errEma * kTrimGainPerSec, -kMaxTrim, kMaxTrim);
            SDL_SetAudioStreamFrequencyRatio(stream, float(ratio));
        }
        const double queueNow = drop ? queue : queuedSec();
        probe(h, frames, queueNow, nowUs);
        if (!drop)
            SDL_PutAudioStreamData(stream, pcm.data(),
                                   int(size_t(frames) * cfg.channels * sizeof(float)));

        // Telemetry: when this block's first sample reaches the speaker.
        const double playoutUs = double(nowUs) + queueNow / ratio * 1e6 +
                                 outputLatencySec * 1e6;
        const double audioLagMs = (playoutUs - double(h.serverUs)) / 1e3;
        ++nPackets;
        queueSumMs += queueNow * 1e3;
        targetSumMs += desired * 1e3;
        audioLagSumMs += audioLagMs;
        if (haveVideoLag && !drop) {
            const double skew = audioLagMs - videoLagUs / 1e3;
            skewSumMs += skew;
            skewMinMs = std::min(skewMinMs, skew);
            skewMaxMs = std::max(skewMaxMs, skew);
            ++nSkew;
        }
        flushStats(nowUs);
    }
};

StreamAudio::StreamAudio() : i_(std::make_unique<Impl>()) {}
StreamAudio::~StreamAudio() = default;

void StreamAudio::shutdown() { i_->shutdown(); }

void StreamAudio::onPacket(const std::uint8_t* payload, std::size_t n) {
    wire::AudioPacketHeader h{};
    if (n < offsetof(wire::AudioPacketHeader, payloadBytes) + sizeof(h.payloadBytes)) return;
    std::memcpy(&h, payload, std::min(n, sizeof(h)));
    if (h.magic != wire::kAudioMagic ||
        h.headerBytes < offsetof(wire::AudioPacketHeader, payloadBytes) + sizeof(h.payloadBytes) ||
        h.headerBytes > n || h.payloadBytes > n - h.headerBytes) {
        SPDLOG_WARN("StreamAudio: malformed SP2O ({} bytes) — ignored", n);
        return;
    }
    const std::uint8_t* body = payload + h.headerBytes;
    if (h.kind == wire::kAudioKindConfig) i_->onConfig(body, h.payloadBytes);
    else if (h.kind == wire::kAudioKindOpus) i_->onData(h, body, h.payloadBytes);
}

void StreamAudio::notePresent(std::uint32_t seq, std::uint64_t serverUs) {
    if (serverUs == 0) return;
    const uint64_t now = epochUs();
    const double lag = double(now) - double(serverUs);
    if (!i_->haveVideoLag) {
        i_->videoLagUs = lag;
        i_->haveVideoLag = true;
    } else {
        i_->videoLagUs += kVideoLagEmaAlpha * (lag - i_->videoLagUs);
    }
    i_->presents.push_back({seq, serverUs, now});
    if (i_->presents.size() > kPresentRing) i_->presents.pop_front();
    if (serverUs >= i_->probeFromUs && serverUs <= i_->probeToUs)
        SPDLOG_INFO("AVSYNC present seq={} server_us={} present_us={}", seq, serverUs, now);
}

void StreamAudio::onLifecycle(std::uint8_t kind) {
    switch (kind) {
    case wire::kLifeBackground:
        if (i_->backgrounded) return;
        i_->backgrounded = true;
        audio::onBackground();
        break;
    case wire::kLifeForeground:
        if (!i_->backgrounded) return;
        i_->backgrounded = false;
        audio::onForeground();
        i_->rebuffer("foreground");
        break;
    case wire::kLifeAudioLost:
        if (i_->focusLost) return;
        i_->focusLost = true;
        audio::onAudioFocusLost();
        break;
    case wire::kLifeAudioGained:
        if (!i_->focusLost) return;
        i_->focusLost = false;
        audio::onAudioFocusGained();
        i_->rebuffer("audio focus regained");
        break;
    default:
        break;
    }
}

} // namespace spyder
