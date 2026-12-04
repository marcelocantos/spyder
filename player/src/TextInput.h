// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Glass side of streamed text input (🎯T219.3). The server tells the glass
// when the game wants text (SP2J): the player starts or stops SDL text input
// on its own window, which raises or hides the device keyboard (iOS / Android
// on-screen keyboard, IME on desktop). What the user types comes back as SDL
// text events, which carry string pointers and so cannot ride SP2I; they go
// up as SP2j instead. Key events (Backspace, Return) keep riding SP2I.
//
// Framing mirrors ge's src/bridge/text_input_wire.h (protocol-only
// coupling; the byte layout is wire::TextInputControl /
// wire::TextInputEventHeader in wire/Protocol.h).
#pragma once

#include <wire/Protocol.h>

#include <SDL3/SDL.h>
#include <spdlog/spdlog.h>

#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <cstring>
#include <string>
#include <vector>

namespace spyder::textinput {

// One SDL text event from this glass, owned (the SDL string is only valid
// until the next SDL_PollEvent).
struct TextEvent {
    uint8_t kind = 0;  // wire::kTextEvent*
    std::string text;
    int32_t start = -1;
    int32_t length = -1;
};

// Copy an SDL text event; false for any other event type.
inline bool fromSdl(const SDL_Event& e, TextEvent& out) {
    if (e.type == SDL_EVENT_TEXT_INPUT) {
        out = {wire::kTextEventCommit, e.text.text ? e.text.text : "", -1, -1};
        return !out.text.empty();
    }
    if (e.type == SDL_EVENT_TEXT_EDITING) {
        out = {wire::kTextEventEditing, e.edit.text ? e.edit.text : "", e.edit.start,
               e.edit.length};
        return true;  // empty editing text = composition cleared
    }
    return false;
}

// Whole SP2j message. Text over kMaxTextInputBytes is cut at a UTF-8
// boundary.
inline std::vector<uint8_t> encodeEvent(const TextEvent& ev) {
    size_t n = std::min<size_t>(ev.text.size(), wire::kMaxTextInputBytes);
    while (n > 0 && n < ev.text.size() &&
           (static_cast<uint8_t>(ev.text[n]) & 0xC0) == 0x80) {
        --n;
    }
    wire::TextInputEventHeader eh{};
    eh.kind = ev.kind;
    eh.start = ev.start;
    eh.length = ev.length;
    eh.headerBytes = static_cast<uint16_t>(sizeof(eh));
    const uint32_t payloadLen = static_cast<uint32_t>(sizeof(eh) + n);
    const wire::MessageHeader hdr{wire::kTextInputEventMagic, payloadLen};
    std::vector<uint8_t> out(sizeof(hdr) + payloadLen);
    std::memcpy(out.data(), &hdr, sizeof(hdr));
    std::memcpy(out.data() + sizeof(hdr), &eh, sizeof(eh));
    if (n) std::memcpy(out.data() + sizeof(hdr) + sizeof(eh), ev.text.data(), n);
    return out;
}

// Parse an SP2J payload (after the MessageHeader). Short (older) records
// leave trailing fields at their defaults; longer (newer) ones are cut to
// the fields this build knows. Needs at least magic + version + flags.
inline bool parseControl(const uint8_t* payload, size_t n, wire::TextInputControl& out) {
    constexpr size_t kMin = offsetof(wire::TextInputControl, flags) + 1;
    if (!payload || n < kMin) return false;
    wire::TextInputControl rec{};
    std::memcpy(&rec, payload, std::min(n, sizeof(rec)));
    if (rec.magic != wire::kTextInputControlMagic) return false;
    out = rec;
    return true;
}

// Apply a server text-input state to this glass's window: area first (the
// Android and iOS keyboards read it when they come up), then start / stop.
// The area is normalised to the game surface, which the glass shows full
// window (the same mapping SDL finger coordinates use upstream).
inline void apply(SDL_Window* window, const wire::TextInputControl& c) {
    if (!window) return;
    const bool on = (c.flags & wire::kTextInputActive) != 0;
    if (!on) {
        SDL_StopTextInput(window);
        SPDLOG_INFO("TextInput: SP2J stop — keyboard hidden");
        return;
    }
    if (c.flags & wire::kTextInputHasArea) {
        int ww = 0, wh = 0;
        SDL_GetWindowSize(window, &ww, &wh);
        const SDL_Rect r{static_cast<int>(std::lround(c.areaX * ww)),
                         static_cast<int>(std::lround(c.areaY * wh)),
                         static_cast<int>(std::lround(c.areaW * ww)),
                         static_cast<int>(std::lround(c.areaH * wh))};
        SDL_SetTextInputArea(window, &r, static_cast<int>(std::lround(c.cursor * ww)));
    }
    const SDL_PropertiesID props = SDL_CreateProperties();
    SDL_SetNumberProperty(props, SDL_PROP_TEXTINPUT_TYPE_NUMBER, c.inputType);
    SDL_SetNumberProperty(props, SDL_PROP_TEXTINPUT_CAPITALIZATION_NUMBER, c.capitalization);
    SDL_SetBooleanProperty(props, SDL_PROP_TEXTINPUT_AUTOCORRECT_BOOLEAN,
                           (c.flags & wire::kTextInputAutocorrect) != 0);
    SDL_SetBooleanProperty(props, SDL_PROP_TEXTINPUT_MULTILINE_BOOLEAN,
                           (c.flags & wire::kTextInputMultiline) != 0);
    const bool ok = SDL_StartTextInputWithProperties(window, props);
    SDL_DestroyProperties(props);
    SPDLOG_INFO("TextInput: SP2J start type={} cap={} flags={:#x} area=({:.3f},{:.3f} "
                "{:.3f}x{:.3f}) — keyboard {}",
                c.inputType, c.capitalization, c.flags, c.areaX, c.areaY, c.areaW, c.areaH,
                ok ? "shown" : SDL_GetError());
}

// Hides the keyboard when a session ends. SDL_DestroyWindow does not stop
// text input, and on Android / iOS the keyboard belongs to the activity /
// view controller, so without this a keyboard the server raised would stay
// up after the stream ends (and across a reconnect).
struct StopOnExit {
    SDL_Window* window = nullptr;
    StopOnExit(const StopOnExit&) = delete;
    StopOnExit& operator=(const StopOnExit&) = delete;
    explicit StopOnExit(SDL_Window* w) : window(w) {}
    ~StopOnExit() {
        if (window && SDL_TextInputActive(window)) SDL_StopTextInput(window);
    }
};

} // namespace spyder::textinput
