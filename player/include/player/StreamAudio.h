// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// StreamAudio — plays a ge stream server's game audio on the glass (ge 🎯T218).
//
// The server Opus-encodes its session's mixed SDL audio and sends it as SP2O
// packets (wire::AudioPacketHeader) to a player that advertised
// wire::kStreamFeatAudio. This decodes them into an SDL audio stream on the
// device's default output, registered with spyder::audio so background and
// audio-focus loss silence it.
//
// Jitter buffer and A/V sync: each packet carries serverUs, the server's
// real-time slot for its first sample, on the same clock as the frames'
// FrameMeta serverUs. Every block is scheduled to reach the speaker at
// serverUs + D, one playout lag for the stream, so packets that arrive in a
// burst queue back to back. D is the earliest lag both media can make: the
// 95th percentile of recent audio arrival lags plus a 10 ms margin and the
// output path, or the same percentile of frame arrival lags plus replay and
// display latency, whichever is later. Frames are held to the same schedule
// (frameDueUs) while audio plays, so a frame reaches the screen with the
// audio emitted alongside it instead of a jitter margin ahead of it. Both
// lags include any clock offset between the hosts, which cancels. A block that would play late (the output ran dry in
// a network stall) is dropped so the stream stays on schedule; a small
// frequency-ratio trim (SDL_SetAudioStreamFrequencyRatio) holds the queue on
// schedule against clock drift. The schedule itself is AudioPlayout
// (include/player/AudioPlayout.h), which tools/check-audio-playout.cpp
// exercises.
//
// Thread safety: onPacket may run on the transport's reader thread (so a
// stalled render loop does not delay audio); the other methods run on the
// player loop. All of them serialise on one mutex.
#pragma once

#include <cstddef>
#include <cstdint>
#include <memory>

namespace spyder {

class StreamAudio {
public:
    StreamAudio();
    ~StreamAudio();

    StreamAudio(const StreamAudio&) = delete;
    StreamAudio& operator=(const StreamAudio&) = delete;

    // One SP2O payload (the bytes after the wire::MessageHeader).
    void onPacket(const std::uint8_t* payload, std::size_t n);

    // A frame whose FrameMeta serverUs is known was just presented.
    void notePresent(std::uint32_t seq, std::uint64_t serverUs);

    // A frame stamped serverUs arrived at arrivalUs (epoch µs). Call once
    // per frame the glass can hold until frameDueUs.
    void noteFrameArrival(std::uint64_t serverUs, std::uint64_t arrivalUs);

    // Epoch µs at which to present that frame so it reaches the screen with
    // its audio; 0 means present now (no audio playing, or no schedule yet).
    std::uint64_t frameDueUs(std::uint64_t serverUs, std::uint64_t arrivalUs);

    // Close the output and release SDL audio. Call before SDL_Quit (which
    // frees audio streams itself); later packets are ignored. The destructor
    // calls it too and is safe even after SDL audio is gone.
    void shutdown();

    // A wire::kLife* transition the glass itself raised (background,
    // foreground, audio focus lost / gained).
    void onLifecycle(std::uint8_t kind);

private:
    struct Impl;
    std::unique_ptr<Impl> i_;
};

// Platform audio-focus changes (Android AudioManager focus, iOS
// AVAudioSession interruptions), as wire::kLifeAudioLost / kLifeAudioGained;
// 0 when nothing changed since the last call. Desktop and web: always 0.
std::uint8_t pollAudioFocusChange();

} // namespace spyder
