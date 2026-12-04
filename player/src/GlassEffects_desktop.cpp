// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Glass effects on desktop and web players (🎯T219.2 / 🎯T219.5): no haptic
// actuator and no share / review sheet, so those log. URL and clipboard are
// performed on the player host by GlassEffects.cpp via SDL.

#include <player/GlassEffects.h>

#include <SDL3/SDL.h>

#include <spdlog/spdlog.h>

namespace spyder::glassfx::platform {

std::string haptic(std::uint8_t) { return {}; }

bool share(const std::string& text, const std::string& url) {
    SPDLOG_INFO("GlassEffects: (desktop) share requested — text='{}' url='{}'", text, url);
    return false;
}

bool reviewPrompt() {
    SPDLOG_INFO("GlassEffects: (desktop) store review prompt requested");
    return false;
}

bool clipboardSet(const std::string& text) {
    return SDL_SetClipboardText(text.c_str());
}

} // namespace spyder::glassfx::platform
