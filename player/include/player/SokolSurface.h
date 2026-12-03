// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// SokolSurface — platform-owned sokol_gfx swapchain for spyder's native player
// (🎯T256.1 macOS Metal, 🎯T256.2 iOS Metal/Sim, 🎯T256.3 Android Vulkan/GLES3).
#pragma once

#include <wire/Protocol.h>
#include "sokol_gfx.h"

#include <cstdint>
#include <functional>
#include <memory>

struct SDL_Window;

namespace spyder {

class SokolSurface {
public:
    explicit SokolSurface(SDL_Window* window);
    ~SokolSurface();

    SokolSurface(const SokolSurface&) = delete;
    SokolSurface& operator=(const SokolSurface&) = delete;

    bool valid() const;
    int width() const;
    int height() const;

    // Acquire next swapchain drawable / sync size. Returns false if frame
    // cannot be presented right now (e.g. backgrounded / surface lost).
    bool acquireSwapchain(sg_swapchain& outSwapchain);

    // Finish presentation after sg_commit() has been called (runs optional
    // readback capture for parity oracle 🎯T204.7 and releases drawable).
    void presentFrame();

    // Populate wire::PlayerCapabilities from the live sokol_gfx backend and
    // sg_query_pixelformat() probes (🎯T128.9.1).
    void fillCapabilities(wire::PlayerCapabilities& out) const;

    // Lifecycle hooks (background/foreground/fold-unfold rebuild on Android).
    void onBackground();
    void onForeground();
    void onResize(int pxW, int pxH);

    // One-shot RGBA8 framebuffer readback after next sg_commit (parity oracle).
    using CaptureSink = std::function<void(const uint8_t* rgba, int w, int h)>;
    void captureNextFrame(CaptureSink sink);

    struct Impl;

private:
    std::unique_ptr<Impl> m_;
};

} // namespace spyder
