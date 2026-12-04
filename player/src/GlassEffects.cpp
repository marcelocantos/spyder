// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Glass effects (🎯T219.2 / 🎯T219.5): SP2U decode, dispatch, SP2u replies.
// URL and clipboard go through SDL, which already speaks each platform's
// native opener and pasteboard; haptics, share and review are per platform.

#include <player/GlassEffects.h>
#include <player/PlayerWireBridge.h>
#include <wire/Protocol.h>

#include <SDL3/SDL.h>
#include <spdlog/spdlog.h>

#include <algorithm>
#include <cstring>

namespace spyder::glassfx {

namespace {

const char* kindName(std::uint8_t kind) {
    switch (kind) {
    case wire::kGlassEffectHaptic:       return "haptic";
    case wire::kGlassEffectOpenUrl:      return "open-url";
    case wire::kGlassEffectShare:        return "share";
    case wire::kGlassEffectClipboardSet: return "clipboard-set";
    case wire::kGlassEffectClipboardGet: return "clipboard-get";
    case wire::kGlassEffectReviewPrompt: return "review-prompt";
    default:                             return "unknown";
    }
}

const char* hapticName(std::uint8_t style) {
    switch (style) {
    case wire::kGlassHapticImpactLight:   return "impact-light";
    case wire::kGlassHapticImpactMedium:  return "impact-medium";
    case wire::kGlassHapticImpactHeavy:   return "impact-heavy";
    case wire::kGlassHapticImpactSoft:    return "impact-soft";
    case wire::kGlassHapticImpactRigid:   return "impact-rigid";
    case wire::kGlassHapticNotifySuccess: return "notify-success";
    case wire::kGlassHapticNotifyWarning: return "notify-warning";
    case wire::kGlassHapticNotifyError:   return "notify-error";
    case wire::kGlassHapticSelection:     return "selection";
    default:                              return "unknown";
    }
}

void perform(PlayerWireBridge& wire, const Request& r, bool headless) {
    if (headless) {
        SPDLOG_INFO("GlassEffects: {} (headless — logged, not performed)",
                    kindName(r.kind));
        if (r.kind == wire::kGlassEffectClipboardGet) {
            wire.sendGlassEffectReply(encodeReply(r.kind, wire::kGlassReplyUnavailable,
                                                  r.requestId, {}));
        }
        return;
    }
    switch (r.kind) {
    case wire::kGlassEffectHaptic: {
        const std::string how = platform::haptic(r.style);
        if (how.empty()) SPDLOG_INFO("GlassEffects: haptic {} ignored on this glass",
                                     hapticName(r.style));
        else SPDLOG_INFO("GlassEffects: played haptic {} via {}", hapticName(r.style), how);
        break;
    }
    case wire::kGlassEffectOpenUrl: {
        const bool ok = SDL_OpenURL(r.url.c_str());
        if (ok) SPDLOG_INFO("GlassEffects: opened URL {}", r.url);
        else SPDLOG_WARN("GlassEffects: open URL {} failed: {}", r.url, SDL_GetError());
        break;
    }
    case wire::kGlassEffectShare: {
        const bool ok = platform::share(r.text, r.url);
        SPDLOG_INFO("GlassEffects: share sheet {} (text='{}' url='{}')",
                    ok ? "shown" : "not shown", r.text, r.url);
        break;
    }
    case wire::kGlassEffectClipboardSet: {
        const bool ok = SDL_SetClipboardText(r.text.c_str());
        if (ok) SPDLOG_INFO("GlassEffects: clipboard set ({} bytes): '{}'", r.text.size(), r.text);
        else SPDLOG_WARN("GlassEffects: clipboard set failed: {}", SDL_GetError());
        break;
    }
    case wire::kGlassEffectClipboardGet: {
        std::uint8_t status = wire::kGlassReplyEmpty;
        std::string text;
        if (SDL_HasClipboardText()) {
            if (char* s = SDL_GetClipboardText()) {
                text = s;
                SDL_free(s);
                status = wire::kGlassReplyOk;
            } else {
                status = wire::kGlassReplyUnavailable;
            }
        }
        wire.sendGlassEffectReply(encodeReply(r.kind, status, r.requestId, text));
        SPDLOG_INFO("GlassEffects: clipboard read for request {} → status {} ({} bytes)",
                    r.requestId, status, text.size());
        break;
    }
    case wire::kGlassEffectReviewPrompt: {
        const bool ok = platform::reviewPrompt();
        SPDLOG_INFO("GlassEffects: review prompt {}", ok ? "shown" : "not shown");
        break;
    }
    default:
        SPDLOG_INFO("GlassEffects: unknown kind {} ignored", r.kind);
        break;
    }
}

} // namespace

bool decodeRequest(const std::uint8_t* p, std::size_t n, Request& out) {
    wire::GlassEffect h{};
    if (!p || n < sizeof(h)) return false;
    std::memcpy(&h, p, sizeof(h));
    if (h.magic != wire::kGlassEffectMagic) return false;
    if (h.headerBytes < sizeof(h) || h.headerBytes > n) return false;
    if (h.textLen > wire::kMaxGlassEffectTextBytes ||
        h.urlLen > wire::kMaxGlassEffectTextBytes)
        return false;
    if (std::size_t(h.headerBytes) + h.textLen + h.urlLen > n) return false;
    const char* s = reinterpret_cast<const char*>(p + h.headerBytes);
    out.kind = h.kind;
    out.style = h.style;
    out.requestId = h.requestId;
    out.text.assign(s, h.textLen);
    out.url.assign(s + h.textLen, h.urlLen);
    return true;
}

std::vector<std::uint8_t> encodeReply(std::uint8_t kind, std::uint8_t status,
                                      std::uint32_t requestId, const std::string& text) {
    wire::GlassEffectReply h{};
    h.headerBytes = static_cast<std::uint16_t>(sizeof(h));
    h.kind = kind;
    h.status = status;
    h.requestId = requestId;
    h.textLen = static_cast<std::uint32_t>(
        std::min<std::size_t>(text.size(), wire::kMaxGlassEffectTextBytes));
    std::vector<std::uint8_t> out(sizeof(h) + h.textLen);
    std::memcpy(out.data(), &h, sizeof(h));
    std::memcpy(out.data() + sizeof(h), text.data(), h.textLen);
    return out;
}

void service(PlayerWireBridge& wire, bool headless) {
    std::vector<std::vector<std::uint8_t>> pending;
    if (!wire.pollGlassEffects(pending)) return;
    for (const auto& payload : pending) {
        Request r;
        if (!decodeRequest(payload.data(), payload.size(), r)) {
            SPDLOG_WARN("GlassEffects: malformed SP2U ({} bytes) ignored", payload.size());
            continue;
        }
        perform(wire, r, headless);
    }
}

} // namespace spyder::glassfx
