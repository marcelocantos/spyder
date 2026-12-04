// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T219.4 The glass's simulated purchase sheet. A streamed game asks the
// player to confirm a purchase (SP2P); spyder's generic player is not the
// game's App Store / Play listing, so it cannot charge anyone. It shows a
// native sheet clearly labelled as a simulated purchase, with the product's
// title, price and id and Buy / Cancel buttons, and reports the choice.
//
// Platform impls: IapSheet_android.cpp (AlertDialog via PlayerActivity),
// IapSheet_ios.mm (UIAlertController), IapSheet_sdl.cpp (desktop SDL message
// box; unavailable on web).
#pragma once

#include <cstdint>
#include <functional>
#include <string>

namespace spyder::iapsheet {

struct Listing {
    std::uint32_t requestId = 0;
    std::string   productId;
    std::string   title;
    std::string   price;
    std::string   game;          // server catalogue name
    bool          consumable = false;
};

enum class Choice { Buy, Cancel, Failed };

// Called exactly once per show() unless dismiss() won the race. May run on
// any thread (Android: the UI thread); PlayerIap queues it.
using Done = std::function<void(std::uint32_t requestId, Choice, std::string reason)>;

// True when this build can show the sheet — the player then advertises
// wire::kStreamFeatIap. SPYDER_PLAYER_NO_IAP=1 hides it (old-player drills).
bool available();

void show(const Listing&, Done done);

// The server abandoned the request (SP2P Cancel) or the session ended:
// close the sheet without answering.
void dismiss(std::uint32_t requestId);

// Shared body text, so every platform says the same thing.
inline std::string sheetTitle() { return "Simulated purchase \xe2\x80\x94 no charge"; }
inline std::string sheetMessage(const Listing& l) {
    std::string m = l.title + "\n" + l.price + "\n\nProduct: " + l.productId;
    if (l.consumable) m += " (consumable)";
    if (!l.game.empty()) m += "\nGame: " + l.game;
    m += "\n\nThis is spyder's stream player, not the game's store. "
         "No money changes hands.";
    return m;
}

} // namespace spyder::iapsheet
