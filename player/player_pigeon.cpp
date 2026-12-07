// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T93.3 — the player bound to a spyder daemon over pigeon.
//
//   token? ──pair──▶ binding ──connect──▶ catalogue picker ──select──▶ session
//                                              ▲                          │
//                                              └──── session ends ────────┘
//
// The picker is a plain SDL_Renderer window that lists the daemon's stream
// servers. Choosing one tears the picker window down and runs the ordinary
// playerCore session with its wire on a pigeon `wire/<server>` stream; when
// the server ends the session the picker comes back. Blocking pigeon calls
// (pair, connect) run on a worker thread so the window keeps pumping events,
// which mobile OSes require.

#include "player_core.h"

#include <player/FontLoader.h>
#include <player/PigeonLink.h>
#include <player/SecretStore.h>
#include <player/Signal.h>
#include <player/text.h>

#include <SDL3/SDL.h>
#include <spdlog/spdlog.h>
#ifdef __APPLE__
#include <TargetConditionals.h>
#endif

#include <algorithm>
#include <atomic>
#include <future>
#include <map>
#include <memory>
#include <mutex>
#include <optional>
#include <thread>

namespace {

constexpr const char* kBindingKey = "pigeon.binding"; // see PigeonLink.cpp
constexpr uint64_t kReconnectMinMs = 1000;
constexpr uint64_t kReconnectMaxMs = 10000;
// How long a preselected server waits for an unanswered local-network
// prompt before it plays over the relay. Unattended runs cannot answer it
// (🎯T270: spyder cannot tap the iOS prompt), so the wait is bounded.
constexpr uint64_t kPreselectLanHoldMs = 10000;

constexpr spyder::la::float4 kText{0.92f, 0.94f, 0.97f, 1.0f};
constexpr spyder::la::float4 kDim{0.60f, 0.64f, 0.70f, 1.0f};
constexpr spyder::la::float4 kAccent{0.45f, 0.78f, 1.0f, 1.0f};

// The picker window: text rows on an SDL_Renderer, nothing else.
class Picker {
public:
    Picker() {
#if defined(__ANDROID__) || (defined(__APPLE__) && TARGET_OS_IOS)
        const SDL_WindowFlags flags = SDL_WINDOW_HIGH_PIXEL_DENSITY | SDL_WINDOW_FULLSCREEN;
#else
        const SDL_WindowFlags flags = SDL_WINDOW_HIGH_PIXEL_DENSITY | SDL_WINDOW_RESIZABLE;
#endif
        win_ = SDL_CreateWindow("Spyder Player", 720, 900, flags);
        if (!win_) {
            SPDLOG_ERROR("picker: SDL_CreateWindow failed: {}", SDL_GetError());
            return;
        }
        ren_ = SDL_CreateRenderer(win_, nullptr);
        if (!ren_) SPDLOG_ERROR("picker: SDL_CreateRenderer failed: {}", SDL_GetError());
        SDL_SetRenderVSync(ren_, 1);
        try {
            font_ = spyder::resolveFont("system:sans-serif");
        } catch (const std::exception& ex) {
            SPDLOG_WARN("picker: no system font ({}); text will be missing", ex.what());
        }
    }
    ~Picker() {
        for (auto& [k, t] : cache_) SDL_DestroyTexture(t.tex);
        if (ren_) SDL_DestroyRenderer(ren_);
        if (win_) SDL_DestroyWindow(win_);
    }
    Picker(const Picker&) = delete;
    Picker& operator=(const Picker&) = delete;

    bool ok() const { return win_ && ren_; }

    // Window size in pixels, and the pixel density (rows scale with it).
    void size(int& w, int& h, float& density) const {
        SDL_GetWindowSizeInPixels(win_, &w, &h);
        density = SDL_GetWindowPixelDensity(win_);
        if (density <= 0) density = 1;
    }
    float density() const {
        float d = SDL_GetWindowPixelDensity(win_);
        return d > 0 ? d : 1;
    }

    void begin() {
        SDL_SetRenderDrawColor(ren_, 18, 20, 26, 255);
        SDL_RenderClear(ren_);
    }
    void rect(float x, float y, float w, float h, Uint8 r, Uint8 g, Uint8 b) {
        SDL_SetRenderDrawColor(ren_, r, g, b, 255);
        SDL_FRect fr{x, y, w, h};
        SDL_RenderFillRect(ren_, &fr);
    }
    // Draws text with its top-left at (x, y) in pixels; returns its height.
    float text(const std::string& s, float x, float y, float sizePx, spyder::la::float4 color) {
        if (s.empty() || font_.path.empty()) return sizePx;
        const std::string key = s + '\x1f' + std::to_string(int(sizePx)) + '\x1f' +
                                std::to_string(int(color.x * 255)) + std::to_string(int(color.w * 255));
        auto it = cache_.find(key);
        if (it == cache_.end()) {
            auto px = spyder::rasterizeTextToPixels(s, font_, sizePx, color);
            Tex t{};
            if (!px.isNull()) {
                t.tex = SDL_CreateTexture(ren_, SDL_PIXELFORMAT_ABGR8888,
                                          SDL_TEXTUREACCESS_STATIC, px.width, px.height);
                if (t.tex) {
                    SDL_UpdateTexture(t.tex, nullptr, px.rgba.data(), px.width * 4);
                    SDL_SetTextureBlendMode(t.tex, SDL_BLENDMODE_BLEND_PREMULTIPLIED);
                }
                t.w = px.width;
                t.h = px.height;
            }
            it = cache_.emplace(key, t).first;
            if (cache_.size() > 256) trimCache(key);
        }
        if (it->second.tex) {
            SDL_FRect dst{x, y, float(it->second.w), float(it->second.h)};
            SDL_RenderTexture(ren_, it->second.tex, nullptr, &dst);
        }
        return std::max(sizePx, float(it->second.h));
    }
    void end() { SDL_RenderPresent(ren_); }

private:
    struct Tex {
        SDL_Texture* tex = nullptr;
        int w = 0, h = 0;
    };
    void trimCache(const std::string& keep) {
        for (auto it = cache_.begin(); it != cache_.end();) {
            if (it->first == keep) { ++it; continue; }
            SDL_DestroyTexture(it->second.tex);
            it = cache_.erase(it);
        }
    }

    SDL_Window* win_ = nullptr;
    SDL_Renderer* ren_ = nullptr;
    spyder::FontRef font_;
    std::map<std::string, Tex> cache_;
};

std::string orientationLabel(const std::string& o) {
    return o.empty() ? "any orientation" : o;
}

std::string shortID(const std::string& id) { return id.size() > 8 ? id.substr(0, 8) : id; }

} // namespace

bool pigeonBound(const std::string& storeDir) {
    if (!storeDir.empty()) spyder::secret::setDirectory(storeDir);
    std::vector<uint8_t> b;
    return spyder::secret::load(kBindingKey, b);
}

int playerPigeon(const PigeonOptions& po, const PlayerOptions& baseOpts) {
    spyder::installSignalHandlers();
    if (!po.storeDir.empty()) spyder::secret::setDirectory(po.storeDir);
    SDL_SetHint(SDL_HINT_TOUCH_MOUSE_EVENTS, "0");
    SDL_SetHint(SDL_HINT_MOUSE_TOUCH_EVENTS, "0");
    if (!SDL_Init(SDL_INIT_VIDEO | SDL_INIT_SENSOR)) {
        SPDLOG_ERROR("SDL_Init failed: {}", SDL_GetError());
        return 1;
    }
    SPDLOG_INFO("spyder player starting in pigeon mode (secrets: {})",
                spyder::secret::describe());

    spyder::PigeonLink link({po.caFile, po.insecureSkipVerify, po.relayOverride, po.lan});
    if (po.forget) link.forget();

    // Background work: one blocking pigeon call at a time.
    std::future<void> job;
    auto busy = [&] {
        return job.valid() && job.wait_for(std::chrono::seconds(0)) != std::future_status::ready;
    };
    std::mutex statusMu;
    std::string status;
    auto setStatus = [&](std::string s) {
        std::lock_guard<std::mutex> lk(statusMu);
        status = std::move(s);
    };

    // Pairing confirmation: the worker publishes the code and waits for the
    // verdict (a tap on the picker, or auto-confirm for automation).
    std::mutex codeMu;
    std::string pendingCode;
    std::optional<std::promise<bool>> verdict;

    std::string token = po.token;
    std::string preselect = po.serverName;
    std::atomic<uint64_t> nextConnectAt{0};
    std::atomic<uint64_t> backoff{kReconnectMinMs};
    uint64_t lanHoldSince = 0; // when the preselect began waiting on the prompt
    int rc = 0;

    auto startPair = [&] {
        const std::string tok = std::move(token);
        token.clear();
        setStatus("Pairing...");
        job = std::async(std::launch::async, [&, tok] {
            std::string err;
            const bool ok = link.pair(tok, [&](const std::string& code) {
                if (po.autoConfirm) {
                    setStatus("Code " + code + " - accepted automatically");
                    return true;
                }
                std::future<bool> f;
                {
                    std::lock_guard<std::mutex> lk(codeMu);
                    pendingCode = code;
                    verdict.emplace();
                    f = verdict->get_future();
                }
                const bool v = f.get();
                std::lock_guard<std::mutex> lk(codeMu);
                pendingCode.clear();
                verdict.reset();
                return v;
            }, &err);
            setStatus(ok ? "Paired" : "Pairing failed: " + err);
            nextConnectAt = 0;
        });
    };
    auto startConnect = [&] {
        setStatus("Connecting to spyder " + shortID(link.peerInstanceID()) + "...");
        job = std::async(std::launch::async, [&] {
            std::string err;
            if (link.connect(&err)) {
                setStatus("Connected");
                backoff = kReconnectMinMs;
            } else {
                setStatus("Not connected: " + err);
                nextConnectAt = SDL_GetTicks() + backoff.load();
                backoff = std::min(backoff.load() * 2, kReconnectMaxMs);
            }
        });
    };

    if (!token.empty()) startPair();

    bool quit = false;
    while (!quit && !spyder::shouldQuit()) {
        // Heap-held so it can be destroyed before the session: iOS allows one
        // window per display, and the session creates its own.
        auto pickerHolder = std::make_unique<Picker>();
        Picker& picker = *pickerHolder;
        if (!picker.ok()) { rc = 1; break; }
        std::optional<std::string> chosen;
        int selected = 0;
        float rowTop = 0, rowH = 1;
        size_t rowCount = 0;

        while (!quit && !chosen && !spyder::shouldQuit()) {
            // Drive the state machine.
            if (!busy()) {
                if (!token.empty()) {
                    startPair();
                } else if (link.lanUpgradeReady()) {
                    // The session started on the relay while the
                    // local-network permission was missing; it is granted
                    // now. Only the picker gets here, so no game is cut off.
                    SPDLOG_INFO("pigeon: local-network permission granted; reconnecting for "
                                "the LAN path");
                    link.disconnect();
                    startConnect();
                } else if (link.bound() &&
                           link.state() != spyder::PigeonLink::State::Connected &&
                           SDL_GetTicks() >= nextConnectAt) {
                    startConnect();
                }
            }
            uint64_t gen = 0;
            const auto servers = link.catalog(&gen);
            const bool connected = link.state() == spyder::PigeonLink::State::Connected;
            // Hold a preselected server while the local-network prompt is
            // up, for a while: the answer decides whether it plays over the
            // LAN, but an unattended run must not wait on it for ever.
            bool holdForLan = false;
            if (connected && !preselect.empty() && link.lanAwaitsPermission()) {
                const uint64_t now = SDL_GetTicks();
                if (lanHoldSince == 0) {
                    lanHoldSince = now;
                    SPDLOG_INFO("picker: holding '{}' up to {} ms for the local-network prompt",
                                preselect, kPreselectLanHoldMs);
                }
                holdForLan = now - lanHoldSince < kPreselectLanHoldMs;
                if (!holdForLan) {
                    SPDLOG_INFO("picker: local-network prompt still unanswered; playing '{}' "
                                "over the relay",
                                preselect);
                }
            }
            if (connected && !preselect.empty() && !holdForLan) {
                for (const auto& s : servers) {
                    if (s.name == preselect) {
                        SPDLOG_INFO("picker: preselected server '{}' is in the catalogue", s.name);
                        chosen = s.name;
                        preselect.clear(); // once per launch
                        break;
                    }
                }
                if (chosen) break;
            }
            std::string code;
            {
                std::lock_guard<std::mutex> lk(codeMu);
                code = pendingCode;
            }

            // Input.
            SDL_Event e;
            while (SDL_PollEvent(&e)) {
                std::optional<float> tapY;
                if (e.type == SDL_EVENT_QUIT) quit = true;
                if (e.type == SDL_EVENT_KEY_DOWN) {
                    switch (e.key.key) {
                    case SDLK_ESCAPE: quit = true; break;
                    case SDLK_UP: selected = std::max(0, selected - 1); break;
                    case SDLK_DOWN: selected = std::min(int(servers.size()) - 1, selected + 1); break;
                    case SDLK_Y:
                    case SDLK_RETURN:
                        if (!code.empty()) {
                            std::lock_guard<std::mutex> lk(codeMu);
                            if (verdict) verdict->set_value(true), verdict.reset();
                        } else if (selected >= 0 && size_t(selected) < servers.size()) {
                            chosen = servers[size_t(selected)].name;
                        }
                        break;
                    case SDLK_N:
                        if (!code.empty()) {
                            std::lock_guard<std::mutex> lk(codeMu);
                            if (verdict) verdict->set_value(false), verdict.reset();
                        }
                        break;
                    default: break;
                    }
                }
                if (e.type == SDL_EVENT_MOUSE_BUTTON_UP) tapY = e.button.y * picker.density();
                if (e.type == SDL_EVENT_FINGER_UP) {
                    int w = 0, h = 0;
                    float d = 1;
                    picker.size(w, h, d);
                    tapY = e.tfinger.y * float(h);
                }
                if (tapY) {
                    SPDLOG_INFO("picker: tap at y={:.0f}px (rows from {:.0f}px, {:.0f}px each, {} rows)",
                                *tapY, rowTop, rowH, rowCount);
                    if (!code.empty()) {
                        // Top half accepts, bottom half rejects (see the prompt).
                        int w = 0, h = 0;
                        float d = 1;
                        picker.size(w, h, d);
                        std::lock_guard<std::mutex> lk(codeMu);
                        if (verdict) verdict->set_value(*tapY < float(h) * 0.75f), verdict.reset();
                    } else if (*tapY >= rowTop) {
                        const size_t idx = size_t((*tapY - rowTop) / rowH);
                        if (idx < rowCount && idx < servers.size()) chosen = servers[idx].name;
                    }
                }
            }
            if (chosen) break;

            // Draw.
            int w = 0, h = 0;
            float d = 1;
            picker.size(w, h, d);
            const float pad = 24 * d;
            float y = pad + 24 * d;
            picker.begin();
            y += picker.text("Spyder Player", pad, y, 30 * d, kText) + 8 * d;
            std::string st;
            {
                std::lock_guard<std::mutex> lk(statusMu);
                st = status;
            }
            const std::string who = link.bound() ? "Bound to spyder " + shortID(link.peerInstanceID())
                                                 : "Not bound - launch with a pigeon pairing token";
            y += picker.text(who, pad, y, 16 * d, kDim) + 4 * d;
            if (!st.empty()) y += picker.text(st, pad, y, 16 * d, kDim) + 4 * d;
            y += 16 * d;
            rowCount = 0;
            if (!code.empty()) {
                y += picker.text("Confirmation code", pad, y, 20 * d, kText) + 12 * d;
                y += picker.text(code, pad, y, 64 * d, kAccent) + 16 * d;
                y += picker.text("Check it matches spyder's code.", pad, y, 16 * d, kDim) + 4 * d;
                y += picker.text("Tap above the line (or Y / Enter) to accept.", pad, y, 16 * d, kDim);
                picker.rect(0, float(h) * 0.75f, float(w), 2 * d, 80, 86, 100);
                picker.text("Tap here (or N) to reject.", pad, float(h) * 0.75f + 16 * d, 16 * d, kDim);
            } else if (connected) {
                y += picker.text(servers.empty() ? "No stream servers running on this spyder."
                                                 : "Choose a game:",
                                 pad, y, 20 * d, kText) + 12 * d;
                rowTop = y;
                rowH = 64 * d;
                rowCount = servers.size();
                selected = std::clamp(selected, 0, std::max(0, int(servers.size()) - 1));
                for (size_t i = 0; i < servers.size(); ++i) {
                    const float ry = rowTop + float(i) * rowH;
                    if (int(i) == selected) picker.rect(0, ry, float(w), rowH - 4 * d, 34, 40, 54);
                    picker.text(servers[i].name, pad, ry + 8 * d, 24 * d, kText);
                    picker.text(orientationLabel(servers[i].orientation), pad, ry + 38 * d, 14 * d, kDim);
                }
            }
            picker.end();
            SDL_Delay(16);
        }

        pickerHolder.reset();
        if (!chosen) break;

        // Play the chosen server over pigeon; the picker window is gone.
        auto wire = link.openWire(*chosen);
        if (!wire) {
            setStatus("Could not open " + *chosen);
            continue;
        }
        PlayerOptions opts = baseOpts;
        opts.connection = wire;
        opts.keepSdl = true;
        PlayerOptions::End end = PlayerOptions::End::Error;
        opts.endReason = &end;
        SPDLOG_INFO("picker: playing '{}' over pigeon", *chosen);
        playerCore("", 0, *chosen, opts);
        wire->close();
        SPDLOG_INFO("picker: session with '{}' ended ({})", *chosen,
                    end == PlayerOptions::End::UserQuit     ? "user quit"
                    : end == PlayerOptions::End::WireClosed ? "server ended the session"
                    : end == PlayerOptions::End::ScriptDone ? "script done"
                                                            : "error");
        setStatus("Session with " + *chosen + " ended");
        if (end == PlayerOptions::End::UserQuit || end == PlayerOptions::End::ScriptDone ||
            po.exitAfterSession) {
            quit = true;
        }
    }

    {
        std::lock_guard<std::mutex> lk(codeMu);
        if (verdict) verdict->set_value(false), verdict.reset();
    }
    if (job.valid()) job.wait();
    link.disconnect();
    SDL_Quit();
    SPDLOG_INFO("pigeon player exited");
    return rc;
}
