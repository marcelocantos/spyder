// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Android audio focus (ge 🎯T218). PlayerActivity holds AUDIOFOCUS_GAIN
// while resumed; its OnAudioFocusChangeListener calls
// nativeOnAudioFocusChange on the UI thread, and the player loop drains the
// latest change through pollAudioFocusChange().

#include <player/StreamAudio.h>

#include <wire/Protocol.h>

#include <jni.h>

#include <atomic>

namespace spyder {

namespace {

// android.media.AudioManager focus-change codes.
constexpr int kAudioFocusGain = 1;
constexpr int kAudioFocusLoss = -1;
constexpr int kAudioFocusLossTransient = -2;
constexpr int kAudioFocusLossTransientCanDuck = -3;

std::atomic<std::uint8_t> g_pending{0};
bool g_lost = false;  // player-loop thread only

} // namespace

std::uint8_t pollAudioFocusChange() {
    const std::uint8_t kind = g_pending.exchange(0);
    if (kind == wire::kLifeAudioLost && !g_lost) {
        g_lost = true;
        return kind;
    }
    if (kind == wire::kLifeAudioGained && g_lost) {
        g_lost = false;
        return kind;
    }
    return 0;
}

} // namespace spyder

extern "C" JNIEXPORT void JNICALL
Java_com_spyder_player_PlayerActivity_nativeOnAudioFocusChange(JNIEnv*, jclass,
                                                               jint focusChange) {
    using spyder::g_pending;
    switch (focusChange) {
    case spyder::kAudioFocusGain:
        g_pending.store(wire::kLifeAudioGained);
        break;
    case spyder::kAudioFocusLoss:
    case spyder::kAudioFocusLossTransient:
    case spyder::kAudioFocusLossTransientCanDuck:
        g_pending.store(wire::kLifeAudioLost);
        break;
    default:
        break;
    }
}
