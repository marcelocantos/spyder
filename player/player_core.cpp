// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Thin glue: owns the main loop and wires PlayerWireBridge ↔ PlayerRender.
// All wire concerns live in PlayerWireBridge (bridge/); all SDL / rendering
// concerns live in PlayerRender (render/). This file has no knowledge of
// H.264, sockets, or SDL windowing.

#include "player_core.h"
#include "src/InputScript.h"
#include "src/PerfSession.h"
#include "src/TextInput.h"  // 🎯T219.3
#include <optional>
#include "player_orientation.h"
#include "src/MotionStream.h"

#include <player/FrameLog.h>
#include <player/GlassEffects.h>
#include <player/PlayerRender.h>
#include <player/PlayerIap.h>
#include <player/PlayerWireBridge.h>
#include <player/StreamAudio.h>
#include <wire/Protocol.h>
#include <player/Signal.h>
#include <player/StreamHostPolicy.h>
#include <sqlpipe.h>

// Immersive policy applied on the glass (status bar hide). Desktop stub.
#include "Immersive.h"
#include "IapSheet.h"

#include <SDL3/SDL.h>
#include <spdlog/spdlog.h>

#ifdef __EMSCRIPTEN__
#include <emscripten/emscripten.h>
#include <emscripten/em_js.h>

// Yield one display frame: requestAnimationFrame when the page is visible
// (vsync pacing), with a timeout fallback so hidden pages — where RAF never
// fires — still drain the wire a few times a second. setTimeout alone is
// NOT usable as the pacer: WebKit throttles it to 1 s for inactive pages,
// which ran the whole main loop at 0.3 Hz.
// IDBFS is populated before connect/seed. Each server SP2T push is copied
// into a serialized async syncfs writer; never block the render loop at 2 Hz.
EM_ASYNC_JS(int, spyderWebDurableInit, (), {
    return await SpyderDurableState.init(FS, IDBFS) ? 1 : 0;
});
EM_JS(void, spyderWebDurableWrite, (const char* path, const uint8_t* data, int size), {
    SpyderDurableState.write(FS, UTF8ToString(path), HEAPU8.slice(data, data + size));
});
EM_ASYNC_JS(void, spyderWebDurableFlush, (), {
    try { await SpyderDurableState.flush(); }
    catch (err) { console.error('SP2T: final browser sync failed:', err); }
});

EM_ASYNC_JS(void, spyderWebYield, (), {
    await new Promise((resolve) => {
        const t = setTimeout(resolve, 250);
        requestAnimationFrame(() => { clearTimeout(t); resolve(); });
    });
});

// Browser oracles (🎯T101.5): headless Chrome cannot read spdlog; expose
// present FPS + rung on globalThis for chromedp tests.
EM_JS(void, spyder_browser_note_fps, (double fps, int cmdstream), {
    globalThis.spyderTest = globalThis.spyderTest || {};
    globalThis.spyderTest.lastFPS = fps;
    globalThis.spyderTest.cmdstream = cmdstream;
});
#endif

#include <chrono>
#ifndef __EMSCRIPTEN__
#include <condition_variable>
#include <mutex>
#include <thread>
#endif
#include <algorithm>
#include <cstdint>
#include <cstdlib>
#include <cstring>
#include <deque>
#include <filesystem>
#include <fstream>
#include <memory>
#include <vector>

namespace {

uint64_t epochNowUs() {
    using namespace std::chrono;
    return static_cast<uint64_t>(
        duration_cast<microseconds>(system_clock::now().time_since_epoch()).count());
}

} // namespace

int playerCore(const std::string& host, int port, const std::string& serverName,
               const PlayerOptions& opts) {
    // 🎯T156.7 headless oracle: SDL dummy video driver — full wire bridge,
    // window object for size queries, no display.
    if (opts.headless) SDL_SetHint(SDL_HINT_VIDEO_DRIVER, "dummy");
    spyder::installSignalHandlers();
    spyder::installCrashHandlers();
    SPDLOG_INFO("spyder player starting (H.264 + SP2S cmdstream)");

    // No synthetic mouse/touch events — each input source stays native.
    SDL_SetHint(SDL_HINT_TOUCH_MOUSE_EVENTS, "0");
    SDL_SetHint(SDL_HINT_MOUSE_TOUCH_EVENTS, "0");
    if (!SDL_Init(SDL_INIT_VIDEO | SDL_INIT_SENSOR)) {
        SPDLOG_ERROR("SDL_Init failed: {}", SDL_GetError());
        return 1;
    }

#ifdef __EMSCRIPTEN__
    // Populate IDBFS before the handshake: even an immediate server push
    // cannot race a prior browser snapshot into an empty filesystem.
    const bool webDurableReady = spyderWebDurableInit() != 0;
#endif

    // ── Handshake (🎯T154) — init is seed; discovery is derived ──
    //
    //   SessionHostConfig in spyder::run   fixed constants at process start
    //   server → SessionConfig         first app payload on the wire
    //   player applies that policy     orientation / immersive / sensors / …
    //   player → DeviceInfo            measured once from the configured surface
    //
    // Safe rects are not known before SessionConfig, and are not “updated”
    // after it. They are computed for the first time after policy is on glass.
    auto setEnd = [&](PlayerOptions::End e) {
        if (opts.endReason) *opts.endReason = e;
    };
    setEnd(PlayerOptions::End::Error);
    spyder::PlayerWireBridge::Config wcfg{host, port, serverName};
    wcfg.connection = opts.connection;
    spyder::PlayerWireBridge wire(std::move(wcfg));
    // ge 🎯T218: the game's audio plays here, on the glass.
    spyder::StreamAudio streamAudio;
    wire.setOnAudioPacket([&streamAudio](const std::uint8_t* p, std::size_t n) {
        streamAudio.onPacket(p, n);
    });
    // The audio tap can call into streamAudio from the transport's reader
    // thread: detach it before streamAudio goes away (declared after it, so
    // destroyed first).
    struct AudioTapGuard {
        spyder::PlayerWireBridge& w;
        ~AudioTapGuard() { w.setOnAudioPacket(nullptr); }
    } audioTapGuard{wire};
    // Stream features that depend on this platform's subsystems. Features
    // the bridge handles itself are OR-ed in by sendPlayerCapabilities.
    wire.addStreamFeatures(spyder::motionStreamFeatures());  // 🎯T219.1 SP2Q
    // 🎯T219.4 this glass can confirm a streamed game's purchases.
    if (spyder::iapsheet::available()) wire.addStreamFeatures(wire::kStreamFeatIap);
    wire::SessionConfig cfg{};
    if (!wire.connect(cfg)) {
        streamAudio.shutdown();  // before SDL_Quit frees its stream
        if (!opts.keepSdl) SDL_Quit();
        return 1;
    }
    spyder::PerfSession perfSession(wire);  // 🎯T220
    SPDLOG_INFO("SessionConfig: sensors={:#x} orientation={} transport={} flags={:#x}",
                cfg.sensors, cfg.orientation, cfg.transport, cfg.flags);

    const bool immersive = (cfg.flags & wire::kSessionFlagImmersive) != 0;
    const bool noSaver   = (cfg.flags & wire::kSessionFlagNoScreenSaver) != 0;

    // Same orientation surface as direct: narrow SDL's set before the window
    // exists (DirectRenderHost / SessionHost path). kOrientationAnyLandscape
    // must not fall through as a no-op — TiltBuggy uses it.
    if (cfg.orientation != 0) {
        const char* hint = nullptr;
        switch (cfg.orientation) {
        case wire::kOrientationLandscape:        hint = "LandscapeLeft"; break;
        case wire::kOrientationLandscapeFlipped: hint = "LandscapeRight"; break;
        case wire::kOrientationPortrait:         hint = "Portrait"; break;
        case wire::kOrientationPortraitFlipped:  hint = "PortraitUpsideDown"; break;
        case wire::kOrientationAnyLandscape:     hint = "LandscapeLeft LandscapeRight"; break;
        }
        if (hint) SDL_SetHint(SDL_HINT_ORIENTATIONS, hint);
    }

    spyder::PlayerRender::Config rc;
#ifndef SPYDER_DESKTOP
    rc.borderless = true;
#endif
    rc.orientation = cfg.orientation;
    rc.immersive = immersive;  // discovery: ui-safe after bars are applied
    rc.headless = opts.headless;
    rc.accelOverride = opts.accelOverride;
    rc.deviceClassOverride = opts.deviceClassOverride;
    if (opts.initialW > 0 && opts.initialH > 0) {
        rc.initialW = opts.initialW;
        rc.initialH = opts.initialH;
    }
    spyder::PlayerRender render(rc);
    // 🎯T219.3: a keyboard the server raised (SP2J) goes down with the session.
    const spyder::textinput::StopOnExit textInputGuard(opts.headless ? nullptr : render.window());
    // PlayerRender ctor already called playerForceOrientation (shared with
    // DirectRenderHost::send). Re-apply after glass policy so scenes/VCs that
    // attach during CreateWindow / immersive still get the lock + geometry
    // update — same API, same timing class as "policy on settled glass".

    // Apply the rest of SessionConfig now that a window/activity exists.
    // Blocking applyImmersive waits for the OS layout/insets pass so the
    // subsequent DeviceInfo read sees the configured surface.
    if (immersive) spyder::applyImmersive(true);
    if (noSaver) SDL_DisableScreenSaver();
    if (cfg.sensors & wire::kSensorAccelerometer) render.enableAccelerometer();
    // 🎯T219.1 gyroscope / attitude → SP2Q (null unless asked and supported).
    auto motion = spyder::MotionStreamer::create(cfg);
    if (motion && motion->wantsGyro()) render.enableGyroscope();

    // Direct: playerForceOrientation from DirectRenderHost::send after host
    // is up. Stream: same call after immersive so DeviceInfo is measured on
    // the locked orientation's glass (not a transient pre-rotate portrait).
    if (cfg.orientation != 0)
        playerForceOrientation(cfg.orientation);

    // Wait for the OS to apply the locked orientation to the SDL window.
    // fillDeviceInfo can *report* landscape before the window is landscape
    // (swap heuristic), which makes the server render landscape into a still-
    // portrait glass → letterbox. Pump until the pixel size matches the
    // lock (or a short timeout). Same settle idea as immersive's second kick.
    // Desktop: PlayerRender already created with the preferred aspect; this
    // loop is mainly for mobile OS rotation settle.
    if (cfg.orientation != 0) {
        const bool wantLandscape =
            cfg.orientation == wire::kOrientationLandscape ||
            cfg.orientation == wire::kOrientationLandscapeFlipped ||
            cfg.orientation == wire::kOrientationAnyLandscape;
        const bool wantPortrait =
            cfg.orientation == wire::kOrientationPortrait ||
            cfg.orientation == wire::kOrientationPortraitFlipped;
        for (int i = 0; i < 40; ++i) {
            int w = 0, h = 0, pr = 1;
            // Raw window size — bypass DeviceInfo's swap heuristic.
            if (SDL_Window* win = render.window()) {
                SDL_GetWindowSizeInPixels(win, &w, &h);
                (void)pr;
            }
            const bool ok =
                (wantLandscape && w > h) || (wantPortrait && h > w) ||
                (!wantLandscape && !wantPortrait);
            if (ok && w > 0 && h > 0) {
                SPDLOG_INFO("orientation settle: window {}x{} after {}ms",
                            w, h, i * 25);
                break;
            }
            SDL_PumpEvents();
            SDL_Delay(25);
            if (i == 10 || i == 20) playerForceOrientation(cfg.orientation);
#ifdef SPYDER_DESKTOP
            // Desktop has no UIKit rotation — enforce aspect if still wrong.
            if (i == 0 || i == 15) {
                if (SDL_Window* win = render.window()) {
                    int cw = 0, ch = 0;
                    SDL_GetWindowSize(win, &cw, &ch);
                    if (wantLandscape && cw < ch) {
                        SDL_SetWindowSize(win, ch, cw);
                        SPDLOG_INFO("desktop orientation: resized to {}x{}", ch, cw);
                    } else if (wantPortrait && ch < cw) {
                        SDL_SetWindowSize(win, ch, cw);
                        SPDLOG_INFO("desktop orientation: resized to {}x{}", ch, cw);
                    }
                }
            }
#endif
        }
    }

    {
        wire::DeviceInfo di{};
        render.fillDeviceInfo(di);
        wire.sendDeviceInfo(di);
        wire::PlayerCapabilities caps{};
        render.fillPlayerCapabilities(caps);
        wire.sendPlayerCapabilities(caps);
        SPDLOG_INFO("DeviceInfo {}x{} @{}x class={} safe=({},{} {}x{}) "
                    "draw=({},{} {}x{}) | PlayerCaps v={} backend={} transports={:#x} "
                    "shaders={:#x} textures={:#x}",
                    di.width, di.height, di.pixelRatio, di.deviceClass,
                    di.safeX, di.safeY, di.safeW, di.safeH,
                    di.drawSafeX, di.drawSafeY, di.drawSafeW, di.drawSafeH,
                    caps.version, caps.sokolBackend, caps.transports,
                    caps.shaderFormats, caps.textureFormats);
    }

    // 🎯T154 SP2T: player-authoritative durable db, one file per game
    // (server catalogue name). Connecting to different games does not share
    // state. Layout: <PrefPath squz/spyder-player>/games/<name>.db
    // Fail soft: an uncaught sqlpipe::Error here used to std::terminate the
    // process immediately after DeviceInfo (iOS: attach→detach in ~40ms with
    // zero SP2S frames). Keep the glass alive on :memory: instead.
    std::string playerDbPath = ":memory:";
#ifdef __EMSCRIPTEN__
    // A failed IDBFS mount/populate must not create a false empty seed.
    // Use the same per-catalogue-name path policy as the native player.
    if (webDurableReady) {
        playerDbPath = spyder::durableDbPathForPlayer(
            serverName.c_str(), "/spyder-state/");
    }
#else
    if (char* pref = SDL_GetPrefPath("squz", "spyder-player")) {
        playerDbPath = spyder::durableDbPathForPlayer(serverName.c_str(), pref);
        if (playerDbPath != ":memory:") {
            std::error_code ec;
            std::filesystem::create_directories(
                std::filesystem::path(playerDbPath).parent_path(), ec);
            if (ec) {
                SPDLOG_WARN("SP2T: could not create games dir for {}: {} — "
                            "falling back to :memory:",
                            playerDbPath, ec.message());
                playerDbPath = ":memory:";
            }
        }
        SDL_free(pref);
    }
#endif
    std::unique_ptr<sqlpipe::Database> playerDb;
    try {
        playerDb = std::make_unique<sqlpipe::Database>(playerDbPath);
        SPDLOG_INFO("SP2T: opened durable db {}", playerDbPath);
    } catch (const std::exception& ex) {
        SPDLOG_ERROR("SP2T: open {} failed: {} — falling back to :memory:",
                     playerDbPath, ex.what());
        playerDbPath = ":memory:";
        try {
            playerDb = std::make_unique<sqlpipe::Database>(playerDbPath);
        } catch (const std::exception& ex2) {
            SPDLOG_ERROR("SP2T: :memory: open also failed: {} — continuing "
                         "without durable db",
                         ex2.what());
        }
    }
    if (playerDb) {
        // Only seed when the durable file already has user tables — a fresh
        // empty serialize would clobber the server's schemaDdl on attach.
        try {
            if (spyder::sqliteHasUserTables(playerDb->handle())) {
                std::vector<uint8_t> dump;
                if (spyder::dumpSqliteMain(playerDb->handle(), dump) &&
                    !dump.empty()) {
                    wire.sendSp2tSnapshot(dump);
                    SPDLOG_INFO("SP2T: seeded server from player durable db {} "
                                "({} bytes, game={})",
                                playerDbPath, dump.size(), serverName);
                }
            } else {
                SPDLOG_INFO("SP2T: no prior durable state for game '{}' ({})",
                            serverName, playerDbPath);
            }
        } catch (const std::exception& ex) {
            SPDLOG_WARN("SP2T: seed skipped: {}", ex.what());
        }
    }
    // 🎯T219.4 purchase sheets; the ledger lives beside the game's durable db.
    spyder::PlayerIap iap(serverName, playerDbPath == ":memory:" ? std::string()
                                                                  : playerDbPath + ".iap");
    SPDLOG_INFO("player: entering main loop (wire open={})", wire.isOpen());

    // Mid-session orientation/resize only — re-measure the live surface.
    auto sendViewerDiscovery = [&] {
        wire::DeviceInfo di{};
        render.fillDeviceInfo(di);
        wire.sendDeviceInfo(di);
        wire::PlayerCapabilities caps{};
        render.fillPlayerCapabilities(caps);
        wire.sendPlayerCapabilities(caps);
    };
    // 🎯T156.3 seat promotion: the server re-sends SessionConfig when this
    // player becomes the primary seat; answer with DeviceInfo, same as the
    // connect handshake, so the seat's authority (incl. accelerometer
    // capability) is re-established.
    wire.setOnSessionConfigUpdate([&](const wire::SessionConfig&) {
        SPDLOG_INFO("player: SessionConfig mid-session — re-sending DeviceInfo");
        sendViewerDiscovery();
    });
    struct PlayerFrame { uint64_t timestamp; int decoded; uint32_t lastSeq; float drainMs; float renderMs; float pumpMs; float evMs; float upMs; };
    static FrameLog<PlayerFrame> playerLog(
        [](const std::vector<PlayerFrame>& frames, uint64_t freq) {
            int total = 0, empty = 0, gaps = 0;
            uint32_t prev = 0, minSeq = UINT32_MAX, maxSeq = 0;
            float maxDrain = 0, maxRender = 0, maxGap = 0, maxPump = 0, sumPump = 0;
            float maxEv = 0, sumEv = 0, maxUp = 0, sumUp = 0;
            for (size_t i = 0; i < frames.size(); i++) {
                auto& f = frames[i];
                total += f.decoded;
                if (f.decoded == 0) empty++;
                maxDrain  = std::max(maxDrain,  f.drainMs);
                maxRender = std::max(maxRender, f.renderMs);
                maxPump   = std::max(maxPump,   f.pumpMs);
                sumPump  += f.pumpMs;
                maxEv     = std::max(maxEv,     f.evMs);
                sumEv    += f.evMs;
                maxUp     = std::max(maxUp,     f.upMs);
                sumUp    += f.upMs;
                if (i > 0) {
                    float g = float(frames[i].timestamp - frames[i-1].timestamp)
                            * 1000.f / float(freq);
                    maxGap = std::max(maxGap, g);
                }
                if (f.decoded > 0) {
                    if (prev && f.lastSeq > prev + 1) gaps += f.lastSeq - prev - 1;
                    prev = f.lastSeq;
                    minSeq = std::min(minSeq, f.lastSeq);
                    maxSeq = std::max(maxSeq, f.lastSeq);
                }
            }
            SPDLOG_INFO("PlayerLog: {} ticks, {} decoded ({} empty), seq {}-{} ({} gaps), "
                        "maxDrain={:.1f}ms maxRender={:.1f}ms maxGap={:.1f}ms "
                        "pump avg={:.1f}/max={:.1f}ms ev avg={:.1f}/max={:.1f}ms "
                        "upload avg={:.1f}/max={:.1f}ms",
                        frames.size(), total, empty, minSeq, maxSeq, gaps,
                        maxDrain, maxRender, maxGap,
                        frames.empty() ? 0.f : sumPump / frames.size(), maxPump,
                        frames.empty() ? 0.f : sumEv / frames.size(), maxEv,
                        frames.empty() ? 0.f : sumUp / frames.size(), maxUp);
        });

    // 🎯T156.7 scripted input + trace. Scripted events are injected at the
    // same upstream boundary as pumped device input (wire.sendEvent — the
    // real SP2I marshalling path); the trace records what this glass sent
    // and received, wall-clocked for latency measurement.
    std::optional<ge::InputScriptPlayer> script;
    if (!opts.scriptPath.empty()) {
        std::vector<ge::ScriptedEvent> evs;
        if (ge::loadInputScript(opts.scriptPath, evs)) {
            script.emplace(std::move(evs));
            SPDLOG_INFO("player: input script loaded ({})", opts.scriptPath);
        } else {
            SPDLOG_ERROR("player: input script open failed ({})", opts.scriptPath);
            return 3;
        }
    }
    std::ofstream trace;
    if (!opts.tracePath.empty()) {
        trace.open(opts.tracePath, std::ios::trunc);
        if (trace.good()) {
            wire::DeviceInfo tdi{};
            render.fillDeviceInfo(tdi);
            trace << "{\"k\":\"device\",\"t_ms\":" << SDL_GetTicks()
                  << ",\"class\":" << int(tdi.deviceClass)
                  << ",\"caps\":" << int(tdi.capabilities) << "}\n";
            trace.flush();
        }
    }

    // 🎯T156 PresentTrace: per-present (time, server seq) — the ground
    // truth for display cadence on the glass. Summarized every ~2 s into
    // one log line (per-line logging at 60 Hz is itself a stutter source).
    uint32_t ptLastSeq = 0;
    uint64_t ptLastUs = 0;
    int ptN = 0, ptSmooth = 0, ptSkips = 0, ptHolds = 0;
    double ptMaxDtMs = 0;
    double ptLatSumMs = 0, ptLatMaxMs = 0;
    int ptLatN = 0;

    // 🎯T156: SP2T durable writes happen OFF the render thread. The inline
    // Documents/ write (fopen/trunc/write at 2 Hz) blocked the loop 30-60 ms
    // per push on iOS flash — measured as 2 Hz hold-then-skip judder in
    // PresentTrace. Latest-wins: an unwritten older snapshot is superseded.
    // Web: serialized async IDBFS syncfs writer (no pthreads in wasm).
#ifndef __EMSCRIPTEN__
    std::mutex sp2tMu;
    std::condition_variable sp2tCv;
    std::vector<uint8_t> sp2tPendingBlob;
    bool sp2tExit = false;
    std::thread sp2tWriter([&] {
        for (;;) {
            std::vector<uint8_t> blob;
            {
                std::unique_lock<std::mutex> lk(sp2tMu);
                sp2tCv.wait(lk, [&] {
                    return sp2tExit || !sp2tPendingBlob.empty();
                });
                if (sp2tExit && sp2tPendingBlob.empty()) return;
                blob = std::move(sp2tPendingBlob);
                sp2tPendingBlob.clear();
            }
            std::ofstream out(playerDbPath,
                              std::ios::binary | std::ios::trunc);
            if (out) {
                out.write(reinterpret_cast<const char*>(blob.data()),
                          static_cast<std::streamsize>(blob.size()));
                SPDLOG_INFO("SP2T: wrote durable snapshot {} ({} bytes, game={})",
                            playerDbPath, blob.size(), serverName);
            }
        }
    });
#endif

    uint64_t frameCount = 0;
    spyder::PlayerWireBridge::DecodedFrame decodedFrame;
    spyder::PlayerWireBridge::CmdDisplayFrame cmdFrame;
    // Present-rate meter for the ≥55 fps gate (cmdstream + video).
    uint64_t fpsWindowStart = SDL_GetPerformanceCounter();
    uint64_t fpsWindowFrames = 0;
    bool fpsWindowCmdstream = false;
    size_t fpsWindowLastWire = 0;
    uint32_t fpsWindowLastSeq = 0;
    const uint64_t freq = SDL_GetPerformanceFrequency();
    // Sokol packets waiting for a present slot (🎯T256.3). Packets can arrive
    // in bursts (adb reverse over USB delivers two or three at once), and
    // drawing only the newest of a burst drops the rest. Each loop iteration
    // presents one packet, so a burst spreads over consecutive vsyncs; beyond
    // kMaxSokolBacklog the oldest are applied without drawing to cap latency.
    std::deque<spyder::PlayerWireBridge::SokolPacket> sokolBacklog;
    constexpr size_t kMaxSokolBacklog = 3;
    // Packets held for their audio (ge 🎯T218) beyond this many are applied
    // anyway, so a hold cannot grow without bound.
    constexpr size_t kMaxSokolHeld = 16;
    // Packets that may queue behind one whose blobs are still loading (about
    // 10 s at 60 fps) before the oldest are replayed anyway, loading on this
    // thread.
    constexpr size_t kMaxSokolBlobWait = 600;
    // ge 🎯T128.11 touch-to-glass probe (SPYDER_TOUCH_PROBE=1): log every
    // finger-down sent, and every frame presented in the window after it.
    const bool touchProbe = [] {
        const char* v = std::getenv("SPYDER_TOUCH_PROBE");
        return v && *v && std::strcmp(v, "0") != 0;
    }();
    constexpr uint64_t kTouchProbeWindowUs = 600'000;
    uint64_t touchProbeUntilUs = 0;
    int touchProbeDowns = 0;
    if (touchProbe) SPDLOG_INFO("TOUCHPROBE on (window {} ms)", kTouchProbeWindowUs / 1000);

    while (!spyder::shouldQuit()) {
        const uint64_t tEv0 = SDL_GetPerformanceCounter();
        auto pump = render.pumpEvents();
        if (pump.quit) {
            SPDLOG_INFO("player: exit — SDL quit event");
            setEnd(PlayerOptions::End::UserQuit);
            break;
        }
        if (pump.surfaceChanged) sendViewerDiscovery();
        if (pump.lifecycleKind != 0) {
            wire::ViewerLifecycle life{};
            life.kind = pump.lifecycleKind;
            life.memoryLevel = pump.lifecycleMemoryLevel;
            wire.sendLifecycle(life);
            streamAudio.onLifecycle(pump.lifecycleKind);
        }
        if (const uint8_t focus = spyder::pollAudioFocusChange()) {
            wire::ViewerLifecycle life{};
            life.kind = focus;  // kLifeAudioLost / kLifeAudioGained → server pause
            wire.sendLifecycle(life);
            streamAudio.onLifecycle(focus);
        }
        // 🎯T219.3: typed text (SP2j) interleaves with key events (SP2I) in
        // the order SDL delivered them.
        for (size_t i = 0, ti = 0; i <= pump.upstreamEvents.size(); ++i) {
            for (; ti < pump.textEvents.size() && pump.textEvents[ti].order <= i; ++ti) {
                const auto& t = pump.textEvents[ti];
                wire.sendTextEvent(t.kind, t.text, t.start, t.length);
            }
            if (i < pump.upstreamEvents.size()) {
                const SDL_Event& e = pump.upstreamEvents[i];
                wire.sendEvent(e);
                if (touchProbe && e.type == SDL_EVENT_FINGER_DOWN) {
                    // ge 🎯T128.11: SDL stamps the event when the OS hands
                    // it over, on the SDL_GetTicksNS clock; map it to epoch.
                    const uint64_t nowEpoch = epochNowUs();
                    const uint64_t ageUs = (SDL_GetTicksNS() - e.tfinger.timestamp) / 1000;
                    const uint64_t eventUs = nowEpoch - std::min(ageUs, nowEpoch);
                    ++touchProbeDowns;
                    touchProbeUntilUs = nowEpoch + kTouchProbeWindowUs;
                    SPDLOG_INFO("TOUCHPROBE down n={} finger={} event_us={} sent_us={} "
                                "x={:.3f} y={:.3f}",
                                touchProbeDowns, e.tfinger.fingerID, eventUs, nowEpoch,
                                e.tfinger.x, e.tfinger.y);
                }
            }
        }
        if (motion) {
            if (pump.hasGyro) motion->onGyro(pump.gyro, pump.gyroTimestampNs);
            motion->tick(render.displayOrientation(), SDL_GetTicksNS(),
                         [&](const wire::MotionSample& s) { wire.sendMotionSample(s); });
        }
        // 🎯T219.3 keyboard state down (SP2J) → this glass's window.
        if (wire::TextInputControl tc{}; wire.pollTextInputControl(tc))
            spyder::textinput::apply(opts.headless ? nullptr : render.window(), tc);
        // 🎯T158: server-owned arm state → relative-mouse delivery.
        if (const int arm = wire.pollArmState(); arm >= 0) {
            if (!opts.headless) render.setRelativeMouseArmed(arm == 1);
            if (trace.good()) {
                trace << "{\"k\":\"armstate\",\"t_ms\":" << SDL_GetTicks()
                      << ",\"armed\":" << arm << "}\n";
                trace.flush();
            }
        }
        if (script && !script->done()) {
            script->poll(static_cast<uint32_t>(SDL_GetTicks()),
                         [&](const SDL_Event& e) {
                             wire.sendEvent(e);
                             if (trace.good()) {
                                 using namespace std::chrono;
                                 const auto eus = duration_cast<microseconds>(
                                     system_clock::now().time_since_epoch())
                                         .count();
                                 trace << "{\"k\":\"inject\",\"t_ms\":"
                                       << SDL_GetTicks() << ",\"e_us\":" << eus
                                       << ",\"type\":" << e.type << "}\n";
                                 trace.flush();
                             }
                         });
        } else if (script && opts.exitAfterScript) {
            SPDLOG_INFO("player: script complete — exiting");
            setEnd(PlayerOptions::End::ScriptDone);
            break;
        }

        const uint64_t tPump0 = SDL_GetPerformanceCounter();
        if (!wire.pump()) {
            SPDLOG_INFO("player: exit — wire closed");
            setEnd(PlayerOptions::End::WireClosed);
            break;
        }
        spyder::glassfx::service(wire, opts.headless);  // 🎯T219.2/.5 SP2U
        // 🎯T154 SP2T: server→player durable push (stream / detach). Write
        // to the per-game file; web serializes syncfs without render stalls.
        {
            std::vector<uint8_t> push;
            if (wire.pollSp2tSnapshot(push) && !push.empty() &&
                playerDbPath != ":memory:") {
#ifndef __EMSCRIPTEN__
                {
                    std::lock_guard<std::mutex> lk(sp2tMu);
                    sp2tPendingBlob = std::move(push); // latest wins
                }
                sp2tCv.notify_one();
#else
                spyderWebDurableWrite(playerDbPath.c_str(), push.data(),
                                      static_cast<int>(push.size()));
#endif
            }
        }
        iap.service(wire);  // 🎯T219.4
        const uint64_t tPump1 = SDL_GetPerformanceCounter();

        bool presentedCmd = false;
        bool presentedSokol = false;
        bool got = false;
        std::vector<spyder::PlayerWireBridge::SokolPacket> sokolPkts;
        if (opts.headless) {
            // Drain and count frames; no GPU. Trace a heartbeat each frame
            // so the oracle can assert sustained delivery.
            if (wire.pollSokolPackets(sokolPkts)) {
                frameCount += static_cast<int>(sokolPkts.size());
                fpsWindowFrames += static_cast<int>(sokolPkts.size());
                cmdFrame.seq = sokolPkts.back().seq;
                cmdFrame.serverUs = sokolPkts.back().serverUs;
                got = true;
            } else if (wire.pollCmdFrame(cmdFrame) || wire.pollFrame(decodedFrame)) {
                frameCount++;
                fpsWindowFrames++;
                got = true;
            }
            if (got && trace.good() && cmdFrame.serverUs != 0 &&
                (frameCount % 60) == 0) {
                using namespace std::chrono;
                const uint64_t epochUs =
                    static_cast<uint64_t>(duration_cast<microseconds>(
                        system_clock::now().time_since_epoch()).count());
                trace << "{\"k\":\"frame_meta\",\"seq\":"
                      << cmdFrame.seq << ",\"server_us\":"
                      << cmdFrame.serverUs << ",\"recv_us\":" << epochUs
                      << "}\n";
                trace.flush();
            }
        } else if (wire.pollSokolPackets(sokolPkts) || !sokolBacklog.empty()) {
            const uint64_t nowSteady = spyder::perfSteadyNowUs();
            const uint64_t nowEpoch = epochNowUs();
            for (auto& p : sokolPkts) {
                p.arrivalEpochUs = p.arrivalSteadyUs != 0 && p.arrivalSteadyUs <= nowSteady
                    ? nowEpoch - (nowSteady - p.arrivalSteadyUs) : nowEpoch;
                streamAudio.noteFrameArrival(p.serverUs, p.arrivalEpochUs);
                sokolBacklog.push_back(std::move(p));
            }
            sokolPkts.clear();
            // A packet waits while blobs it references are still loading from
            // the durable store on the cache's worker: replaying it now would
            // read them on this thread (a warm yourworld2 cold frame read
            // ~130 MB and stalled for seconds). The previous frame stays up
            // and input keeps flowing meanwhile.
            size_t ready = 0;
            for (; ready < sokolBacklog.size(); ++ready) {
                bool loading = false;
                for (const auto& h : sokolBacklog[ready].blobRefs)
                    if (wire.cmdCache()->prefetching(h)) { loading = true; break; }
                if (loading) break;
            }
            // ge 🎯T218: while game audio plays, a packet also waits until it
            // can reach the screen with its audio (StreamAudio::frameDueUs).
            size_t due = 0;
            while (due < ready &&
                   streamAudio.frameDueUs(sokolBacklog[due].serverUs,
                                          sokolBacklog[due].arrivalEpochUs) <= nowEpoch)
                ++due;
            if (sokolBacklog.size() - due > kMaxSokolHeld)
                due = std::min(sokolBacklog.size() - kMaxSokolHeld, ready);
            if (sokolBacklog.size() > kMaxSokolBlobWait)  // loads never finish
                due = sokolBacklog.size() - kMaxSokolBlobWait / 2;
            if (due > 0) {
                // Oldest due packets first; only the last of `take` is drawn.
                const size_t take = due > kMaxSokolBacklog ? due - kMaxSokolBacklog + 1 : 1;
                std::vector<spyder::PlayerRender::SokolPacketView> views;
                views.reserve(take);
                for (size_t k = 0; k < take; ++k) {
                    const auto& p = sokolBacklog[k];
                    views.push_back({p.seq, p.payload.data(), p.payload.size()});
                }
                uint32_t presSeq = 0;
                const uint64_t lastServerUs = sokolBacklog[take - 1].serverUs;
                const uint64_t perfArrival = sokolBacklog[take - 1].arrivalSteadyUs;  // 🎯T220
                const uint64_t perfStart = spyder::perfSteadyNowUs();
                const bool presentedNow =
                    render.replaySokolPackets(wire.cmdCache(), views, presSeq);
                perfSession.onSokolReplay(perfArrival, perfStart, static_cast<int>(take - 1),
                                          presentedNow, render.lastReplayTiming(),
                                          spyder::perfSteadyNowUs());
                sokolBacklog.erase(sokolBacklog.begin(),
                                   sokolBacklog.begin() + static_cast<std::ptrdiff_t>(take));
                if (presentedNow) {
                    cmdFrame.seq = presSeq;
                    cmdFrame.serverUs = lastServerUs;
                    frameCount++;
                    fpsWindowFrames++;
                    got = true;
                    presentedCmd = true;
                    presentedSokol = true;
                }
            }
        } else if (wire.pollCmdFrame(cmdFrame)) {
            render.beginCmdFrame(cmdFrame.contentW, cmdFrame.contentH);
            for (const auto& img : cmdFrame.images) {
                spyder::PlayerRender::CmdImageUpload u;
                u.id = img.id;
                u.w = img.w;
                u.h = img.h;
                u.rgba = img.rgba.data();
                u.rgbaBytes = img.rgba.size();
                render.uploadCmdImage(u);
            }
            for (const auto& run : cmdFrame.runs) {
                spyder::PlayerRender::CmdSpriteRunDraw d;
                d.imageId = run.imageId;
                d.nVerts = run.nVerts;
                d.verts = run.verts.data();
                d.mvp = run.mvp;
                render.drawCmdSpriteRun(d);
            }
            render.endCmdFrame();
            perfSession.onOtherPresent(spyder::perfSteadyNowUs());  // 🎯T220
            frameCount++;
            got = true;
            presentedCmd = true;
            fpsWindowFrames++;
        } else if (wire.pollFrame(decodedFrame)) {
            render.updateVideoTexture(decodedFrame.view());
            if (touchProbe && epochNowUs() < touchProbeUntilUs)
                SPDLOG_INFO("AVSYNC present seq={} server_us={} present_us={} rung=h264",
                            decodedFrame.seq, decodedFrame.serverUs, epochNowUs());
            perfSession.onOtherPresent(spyder::perfSteadyNowUs());  // 🎯T220
            frameCount++;
            got = true;
            fpsWindowFrames++;
        }
        (void)got;
        perfSession.tick(spyder::perfSteadyNowUs());  // 🎯T220 GPU times, pings
        const uint64_t tUp1 = SDL_GetPerformanceCounter();

        spyder::PlayerRender::RenderStats rs{};
        if (!opts.headless && !presentedSokol) rs = render.render();
        if (presentedCmd) {
            const uint64_t nowUs =
                SDL_GetPerformanceCounter() * 1000000ull / freq;
            if (ptLastUs != 0) {
                const double dtMs = double(nowUs - ptLastUs) / 1000.0;
                const uint32_t dseq = cmdFrame.seq - ptLastSeq;
                ptN++;
                if (dseq == 1) ptSmooth++;
                if (dseq >= 2) ptSkips++;
                if (dtMs > 25.0) ptHolds++;
                if (dtMs > ptMaxDtMs) ptMaxDtMs = dtMs;
                if (cmdFrame.serverUs != 0) {
                    using namespace std::chrono;
                    const uint64_t epochUs =
                        static_cast<uint64_t>(duration_cast<microseconds>(
                            system_clock::now().time_since_epoch()).count());
                    const double latMs =
                        (double(epochUs) - double(cmdFrame.serverUs)) / 1000.0;
                    ptLatSumMs += latMs;
                    ptLatN++;
                    if (latMs > ptLatMaxMs) ptLatMaxMs = latMs;
                }
                if (ptN >= 120) {
                    SPDLOG_INFO("PresentTrace: n={} smooth={} skips={} "
                                "holds>25ms={} maxDt={:.1f}ms "
                                "emitLat avg={:.1f}/max={:.1f}ms (n={})",
                                ptN, ptSmooth, ptSkips, ptHolds, ptMaxDtMs,
                                ptLatN ? ptLatSumMs / ptLatN : 0.0,
                                ptLatMaxMs, ptLatN);
                    ptN = ptSmooth = ptSkips = ptHolds = 0;
                    ptMaxDtMs = 0;
                    ptLatSumMs = ptLatMaxMs = 0;
                    ptLatN = 0;
                }
            }
            ptLastSeq = cmdFrame.seq;
            ptLastUs = nowUs;
            streamAudio.notePresent(cmdFrame.seq, cmdFrame.serverUs);
            if (touchProbe && epochNowUs() < touchProbeUntilUs)
                SPDLOG_INFO("AVSYNC present seq={} server_us={} present_us={} rung=cmd",
                            cmdFrame.seq, cmdFrame.serverUs, epochNowUs());
        }
        auto stats = wire.lastPumpStats();
        if (stats.framesThisTick > 0) {
            if (stats.cmdstream) fpsWindowCmdstream = true;
            if (stats.lastWireBytes > 0) fpsWindowLastWire = stats.lastWireBytes;
            fpsWindowLastSeq = stats.lastSeq;
        }
        const float tickHz = float(freq);
        playerLog.record({SDL_GetPerformanceCounter(),
                          stats.framesThisTick, stats.lastSeq,
                          rs.drainMs, rs.renderMs,
                          float(tPump1 - tPump0) * 1000.f / tickHz,
                          float(tPump0 - tEv0) * 1000.f / tickHz,
                          float(tUp1 - tPump1) * 1000.f / tickHz});

        // Log measured present rate every ~1 s (cmdstream / video).
        const uint64_t now = SDL_GetPerformanceCounter();
        const double winSec = double(now - fpsWindowStart) / double(freq);
        if (winSec >= 1.0) {
            const double fps = double(fpsWindowFrames) / winSec;
#ifdef __EMSCRIPTEN__
            spyder_browser_note_fps(fps, fpsWindowCmdstream ? 1 : 0);
#endif
            // 🎯T220: the second's attribution rides on the same line.
            const std::string perfLine = perfSession.roll(
                winSec, spyder::perfSteadyNowUs(), render.window());
            SPDLOG_INFO("PlayerFPS: {:.1f} fps over {:.2f}s ({} frames) "
                        "cmdstream={} last_wire={}B last_seq={} {}",
                        fps, winSec, fpsWindowFrames,
                        fpsWindowCmdstream ? 1 : 0,
                        fpsWindowLastWire, fpsWindowLastSeq, perfLine);
            fpsWindowStart = now;
            fpsWindowFrames = 0;
            fpsWindowCmdstream = false;
            fpsWindowLastWire = 0;
        }

#ifdef __EMSCRIPTEN__
        // Yield to the browser event loop each iteration (ASYNCIFY):
        // delivers WebSocket messages, input events, and display refresh.
        spyderWebYield();
#else
        // In SokolSurface / headless mode there is no SDL_Renderer vsync wait
        // on idle ticks; sleep 1 ms when nothing was presented so we do not
        // busy-spin a core at 300k+ ticks/s.
        if (!got && !presentedSokol && rs.renderMs == 0.0f) {
            SDL_Delay(1);
        }
#endif
    }

#ifdef __EMSCRIPTEN__
    // Graceful wire close waits for the last snapshot before onExit reloads.
    if (playerDbPath != ":memory:") spyderWebDurableFlush();
#else
    {
        std::lock_guard<std::mutex> lk(sp2tMu);
        sp2tExit = true;
    }
    sp2tCv.notify_one();
    sp2tWriter.join();
#endif

    wire.close();
    if (trace.good()) {
        trace << "{\"k\":\"exit\",\"t_ms\":" << SDL_GetTicks()
              << ",\"frames\":" << frameCount << "}\n";
    }
    streamAudio.shutdown();  // before SDL_Quit frees its stream
    if (!opts.keepSdl) SDL_Quit();
    SPDLOG_INFO("Player exited ({} frames decoded)", frameCount);
    return 0;
}
