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
// Jitter buffer and A/V sync: each packet carries serverUs, the server mix
// time of its first sample, on the same clock as the frames' FrameMeta
// serverUs. The glass measures how long frames take from emit to present
// (videoLag, which includes any clock offset between the hosts) and queues
// audio so a block starting at serverUs S plays at about S + videoLag: the
// clock offset cancels, and audio lands with the frames emitted when it was
// mixed. A small frequency-ratio trim (SDL_SetAudioStreamFrequencyRatio)
// holds the queue there against clock drift; large errors are fixed at once
// by dropping a packet or inserting silence. Before any frame timing is
// known (H.264 rung) a fixed jitter target applies.
//
// All methods run on the player's main loop thread.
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
