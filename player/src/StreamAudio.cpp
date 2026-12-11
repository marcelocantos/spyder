// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// StreamAudio — plays a ge stream server's game audio on the glass (ge 🎯T218).
// See include/player/StreamAudio.h for the sync model.

#include <player/StreamAudio.h>

#include <player/AudioPlayout.h>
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
#include <mutex>
#include <vector>

namespace spyder {

namespace {

// Scheduling (playout lag, late drops, rate trim) is AudioPlayout's; see
// include/player/AudioPlayout.h.
//
// Output latency beyond the stream queue: two device buffers plus the
// platform mixer / DAC path (estimates; see the 🎯T218 measurement notes).
#if defined(SPYDER_ANDROID)
constexpr double kPlatformOutputSec = 0.020;
#else
constexpr double kPlatformOutputSec = 0.010;
#endif
// A presented frame reaches the screen about one refresh later (the
// compositor latches it at the next vsync; SurfaceFlinger on the ASUS showed
// a median 18 ms from ready to scan-out). The audio target is the frame on
// screen, not the present call.
constexpr double kDisplayLatencySec = 0.017;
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
// Frames are held for their audio only while it plays: after this long
// without a packet they present on arrival again.
constexpr uint64_t kAudioLiveUs = 500'000;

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
    std::mutex mu;  // onPacket may run on the transport's reader thread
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
    uint64_t lastPacketUs = 0;
    AudioPlayout playout{kPlatformOutputSec, kDisplayLatencySec};

    bool backgrounded = false;
    bool focusLost = false;

    struct Present { uint32_t seq; uint64_t serverUs; uint64_t presentUs; };
    std::deque<Present> presents;

    // Probe.
    double quietSec = 0.0;
    uint64_t probeFromUs = 0, probeToUs = 0;
    int pulses = 0;

    // Stats window.
    uint64_t statsStartUs = 0;
    int nPackets = 0, drops = 0, fills = 0, resets = 0, relags = 0;
    int underruns = 0;  // packets that found the output queue empty
    double queueSumMs = 0, targetSumMs = 0, audioLagSumMs = 0;
    double skewSumMs = 0, skewMinMs = 1e9, skewMaxMs = -1e9;
    int nSkew = 0;
    int nHeld = 0;            // frames held for their audio
    double holdSumMs = 0;     // and for how long, in total
    uint64_t heldServerUs = 0;  // newest frame counted in nHeld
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
        playout.reset();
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
        playout.setOutputLatency(outputLatencySec);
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
                (queueSec + double(onset) / cfg.sampleRate) / playout.ratio() * 1e6 +
                outputLatencySec * 1e6;
            ++pulses;
            SPDLOG_INFO("AVSYNC onset n={} server_us={} playout_us={:.0f} "
                        "audio_lag_ms={:.1f} video_lag_ms={:.1f} queue_ms={:.1f} "
                        "out_est_ms={:.1f} display_est_ms={:.1f} frame_seq={}",
                        pulses, onsetServerUs, playoutUs,
                        (playoutUs - double(onsetServerUs)) / 1e3,
                        playout.haveVideoLag() ? playout.videoLagUs() / 1e3 : -1.0,
                        queueSec * 1e3, outputLatencySec * 1e3,
                        kDisplayLatencySec * 1e3, h.frameSeq);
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
            // video_lag and av_skew are against the frame on screen (present
            // call + display latency estimate).
            SPDLOG_INFO("StreamAudio: pkts={} queue={:.1f}ms target={:.1f}ms "
                        "audio_lag={:.1f}ms video_lag={} av_skew avg={} min={} max={} "
                        "ratio={:.4f} drops={} fills={} underruns={} rebuffers={} relags={} "
                        "peak={:.3f} arrival_spread p50={:.1f} p90={:.1f} p95={:.1f} p99={:.1f} "
                        "max={:.1f}ms D={:.1f}ms video_held={} avg={:.1f}ms",
                        nPackets, queueSumMs / nPackets, targetSumMs / nPackets,
                        audioLagSumMs / nPackets,
                        playout.haveVideoLag()
                            ? fmt::format("{:.1f}ms", playout.videoLagUs() / 1e3) : "n/a",
                        nSkew ? fmt::format("{:.1f}ms", skewSumMs / nSkew) : "n/a",
                        nSkew ? fmt::format("{:.1f}ms", skewMinMs) : "n/a",
                        nSkew ? fmt::format("{:.1f}ms", skewMaxMs) : "n/a",
                        playout.ratio(), drops, fills, underruns, resets, relags, peak,
                        playout.arrivalSpreadMs(0.5), playout.arrivalSpreadMs(0.9),
                        playout.arrivalSpreadMs(0.95), playout.arrivalSpreadMs(0.99),
                        playout.arrivalSpreadMs(1.0), playout.playoutLagUs() / 1e3,
                        nHeld, nHeld ? holdSumMs / nHeld : 0.0);
        }
        statsStartUs = nowUs;
        nPackets = drops = fills = resets = relags = nSkew = underruns = nHeld = 0;
        holdSumMs = 0;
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
        lastPacketUs = nowUs;
        playout.noteArrival(h.serverUs, nowUs);
        if (!primed) {
            SDL_ClearAudioStream(stream);
            putSilence(playout.primeSec(h.serverUs, nowUs));
            primed = true;
        }
        const double queue = queuedSec();
        if (queue <= 0.0) ++underruns;
        const double blockSec = double(frames) / cfg.sampleRate;
        const AudioPlayout::Decision d = playout.decide(h.serverUs, nowUs, queue, blockSec);
        const bool drop = d.action == AudioPlayout::Action::Drop;
        if (drop) {
            ++drops;  // would play late: skip it and stay on schedule
        } else if (d.action == AudioPlayout::Action::PadThenPlay) {
            putSilence(d.padSec);  // would play early: delay it
            ++fills;
        } else {
            SDL_SetAudioStreamFrequencyRatio(stream, float(d.ratio));
        }
        if (d.relagged) ++relags;
        const double queueNow = drop ? queue : queuedSec();
        probe(h, frames, queueNow, nowUs);
        if (!drop)
            SDL_PutAudioStreamData(stream, pcm.data(),
                                   int(size_t(frames) * cfg.channels * sizeof(float)));

        // Telemetry: when this block's first sample reaches the speaker.
        const double playoutUs = double(nowUs) + queueNow / playout.ratio() * 1e6 +
                                 outputLatencySec * 1e6;
        const double audioLagMs = (playoutUs - double(h.serverUs)) / 1e3;
        ++nPackets;
        queueSumMs += queueNow * 1e3;
        targetSumMs += playout.primeSec(h.serverUs, nowUs) * 1e3;
        audioLagSumMs += audioLagMs;
        if (playout.haveVideoLag() && !drop) {
            const double skew = audioLagMs - playout.videoLagUs() / 1e3;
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

void StreamAudio::shutdown() {
    std::lock_guard<std::mutex> lk(i_->mu);
    i_->shutdown();
}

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
    std::lock_guard<std::mutex> lk(i_->mu);
    if (h.kind == wire::kAudioKindConfig) i_->onConfig(body, h.payloadBytes);
    else if (h.kind == wire::kAudioKindOpus) i_->onData(h, body, h.payloadBytes);
}

void StreamAudio::notePresent(std::uint32_t seq, std::uint64_t serverUs) {
    if (serverUs == 0) return;
    std::lock_guard<std::mutex> lk(i_->mu);
    const uint64_t now = epochUs();
    i_->playout.notePresent(serverUs, now);
    i_->presents.push_back({seq, serverUs, now});
    if (i_->presents.size() > kPresentRing) i_->presents.pop_front();
    if (serverUs >= i_->probeFromUs && serverUs <= i_->probeToUs)
        SPDLOG_INFO("AVSYNC present seq={} server_us={} present_us={}", seq, serverUs, now);
}

void StreamAudio::noteFrameArrival(std::uint64_t serverUs, std::uint64_t arrivalUs) {
    if (serverUs == 0) return;
    std::lock_guard<std::mutex> lk(i_->mu);
    i_->playout.noteFrameArrival(serverUs, arrivalUs);
}

std::uint64_t StreamAudio::frameDueUs(std::uint64_t serverUs, std::uint64_t arrivalUs) {
    std::lock_guard<std::mutex> lk(i_->mu);
    Impl& m = *i_;
    const uint64_t now = epochUs();
    const bool live = m.primed && !m.backgrounded && !m.focusLost &&
                      now - m.lastPacketUs < kAudioLiveUs;
    if (!live) return 0;
    const uint64_t due = m.playout.frameDueUs(serverUs, arrivalUs);
    if (due > arrivalUs && due <= now && serverUs > m.heldServerUs) {  // hold over
        m.heldServerUs = serverUs;
        ++m.nHeld;
        m.holdSumMs += double(due - arrivalUs) / 1e3;
    }
    return due;
}

void StreamAudio::onLifecycle(std::uint8_t kind) {
    std::lock_guard<std::mutex> lk(i_->mu);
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
