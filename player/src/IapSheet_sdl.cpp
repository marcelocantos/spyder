// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T219.4 Desktop simulated purchase sheet: a modal SDL message box. It
// blocks the player's main loop while open, which is what a store sheet does
// to the glass anyway. Web has no sheet (the bit is not advertised).
//
// SPYDER_IAP_AUTO=buy|cancel answers without UI — for the headless oracle
// player only; it is logged loudly on every request.

#include "IapSheet.h"

#include <SDL3/SDL_messagebox.h>
#include <spdlog/spdlog.h>

#include <cstdlib>
#include <string>

namespace spyder::iapsheet {

namespace {
constexpr int kButtonBuy    = 1;
constexpr int kButtonCancel = 2;

bool envSet(const char* name) {
    const char* v = std::getenv(name);
    return v && *v && std::string(v) != "0";
}
} // namespace

bool available() {
#if defined(__EMSCRIPTEN__)
    return false;
#else
    return !envSet("SPYDER_PLAYER_NO_IAP");
#endif
}

void show(const Listing& l, Done done) {
    if (const char* autoAnswer = std::getenv("SPYDER_IAP_AUTO"); autoAnswer && *autoAnswer) {
        const bool buy = std::string(autoAnswer) == "buy";
        SPDLOG_WARN("IapSheet: SPYDER_IAP_AUTO={} answered request {} ('{}') without a sheet",
                    autoAnswer, l.requestId, l.productId);
        done(l.requestId, buy ? Choice::Buy : Choice::Cancel, {});
        return;
    }
    const std::string title = sheetTitle();
    const std::string message = sheetMessage(l);
    const std::string buyLabel = "Buy " + l.price;
    SDL_MessageBoxButtonData buttons[] = {
        {SDL_MESSAGEBOX_BUTTON_ESCAPEKEY_DEFAULT, kButtonCancel, "Cancel"},
        {SDL_MESSAGEBOX_BUTTON_RETURNKEY_DEFAULT, kButtonBuy, buyLabel.c_str()},
    };
    SDL_MessageBoxData data{};
    data.flags = SDL_MESSAGEBOX_INFORMATION;
    data.title = title.c_str();
    data.message = message.c_str();
    data.numbuttons = SDL_arraysize(buttons);
    data.buttons = buttons;
    int pressed = -1;
    if (!SDL_ShowMessageBox(&data, &pressed)) {
        SPDLOG_WARN("IapSheet: cannot show the purchase sheet: {}", SDL_GetError());
        done(l.requestId, Choice::Failed, "the player could not show a purchase sheet");
        return;
    }
    done(l.requestId, pressed == kButtonBuy ? Choice::Buy : Choice::Cancel, {});
}

void dismiss(std::uint32_t) {
    // The modal box has already returned by the time anything can cancel it.
}

} // namespace spyder::iapsheet
