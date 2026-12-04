// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Glass effects (🎯T219.2 / 🎯T219.5): a streamed ge game asks the glass to
// act on the player's device — haptics, open a URL, the share sheet, the
// clipboard, the store review prompt. The server sends SP2U only when this
// player advertised kStreamFeatGlassEffects; the player performs the effect
// here and answers clipboard reads with SP2u.
//
//   iOS      UIFeedbackGenerator, UIActivityViewController,
//            SKStoreReviewController; URL and clipboard reads via SDL;
//            clipboard writes local-only (no Universal Clipboard to the Mac).
//   Android  Vibrator / view haptic feedback, the ACTION_SEND chooser, a
//            labelled review stand-in dialog (Play's ReviewManager only
//            works for the game's own store listing); URL + clipboard via
//            SDL (ACTION_VIEW intent, ClipboardManager).
//   Desktop  haptics ignored; share / review logged; URL opened and
//            clipboard set on the player host via SDL.
#pragma once

#include <cstddef>
#include <cstdint>
#include <string>
#include <vector>

namespace spyder {

class PlayerWireBridge;

namespace glassfx {

struct Request {
    std::uint8_t kind = 0;   // wire::kGlassEffect*
    std::uint8_t style = 0;  // wire::kGlassHaptic* for haptics
    std::uint32_t requestId = 0;
    std::string text;
    std::string url;
};

// SP2U payload (MessageHeader stripped) → Request. False on a short or
// inconsistent record; tolerates a header grown by a newer server.
bool decodeRequest(const std::uint8_t* p, std::size_t n, Request& out);
// SP2u payload for a clipboard read.
std::vector<std::uint8_t> encodeReply(std::uint8_t kind, std::uint8_t status,
                                      std::uint32_t requestId, const std::string& text);

// Drain SP2U requests the bridge queued during pump() and perform them.
// Called once per main-loop iteration on the SDL main thread. In headless
// oracle mode effects are logged, not performed.
void service(PlayerWireBridge& wire, bool headless);

// Per-platform pieces (GlassEffects_{android,ios,desktop}).
namespace platform {
// Plays one haptic; returns how it was played, or "" when it was not.
std::string haptic(std::uint8_t style);
bool share(const std::string& text, const std::string& url);
// Shows the store review sheet or a clearly labelled stand-in.
bool reviewPrompt();
// Puts text on this device's clipboard. iOS marks it local-only so
// Universal Clipboard does not carry it to a Mac on the same Apple ID
// (which is usually the stream server host).
bool clipboardSet(const std::string& text);
} // namespace platform

} // namespace glassfx
} // namespace spyder
