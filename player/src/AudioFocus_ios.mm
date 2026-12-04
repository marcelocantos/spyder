// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// iOS audio focus (ge 🎯T218): AVAudioSession interruptions (a call, an
// alarm, Siri) silence the game; the end of an interruption that allows
// resumption restores it. Observers are installed on the first poll.

#include <player/StreamAudio.h>

#include <wire/Protocol.h>

#import <AVFoundation/AVFoundation.h>

#include <atomic>

namespace spyder {

namespace {
std::atomic<std::uint8_t> g_pending{0};
bool g_lost = false;  // player-loop thread only
} // namespace

std::uint8_t pollAudioFocusChange() {
    static const bool installed = [] {
        [[NSNotificationCenter defaultCenter]
            addObserverForName:AVAudioSessionInterruptionNotification
                        object:nil
                         queue:nil
                    usingBlock:^(NSNotification* note) {
                      const auto type = static_cast<AVAudioSessionInterruptionType>(
                          [note.userInfo[AVAudioSessionInterruptionTypeKey] unsignedIntegerValue]);
                      if (type == AVAudioSessionInterruptionTypeBegan) {
                          g_pending.store(wire::kLifeAudioLost);
                      } else {
                          g_pending.store(wire::kLifeAudioGained);
                      }
                    }];
        return true;
    }();
    (void)installed;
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
