// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Apple Metal SokolSurface for spyder player (🎯T256.1 macOS + 🎯T256.2 iOS/Sim).

#include <player/SokolSurface.h>

#include <SDL3/SDL.h>
#include <SDL3/SDL_metal.h>
#include <spdlog/spdlog.h>

#import <Metal/Metal.h>
#import <QuartzCore/QuartzCore.h>
#include <TargetConditionals.h>
#if !TARGET_OS_OSX
#import <UIKit/UIKit.h>
#endif

#define SOKOL_IMPL
#define SOKOL_METAL
#include "sokol_gfx.h"
#include "sokol_log.h"

#include <vector>

extern "C" {
void* objc_autoreleasePoolPush(void);
void  objc_autoreleasePoolPop(void*);
}

namespace spyder {

struct SokolSurface::Impl {
    SDL_Window* window = nullptr;
    SDL_MetalView metalView = nullptr;
    CAMetalLayer* layer = nil;
    id<MTLDevice> device = nil;
    id<CAMetalDrawable> currentDrawable = nil;
    id<MTLCommandQueue> captureQueue = nil;
    void* framePool = nullptr;
    CaptureSink captureSink;
    int width = 0;
    int height = 0;
    bool ok = false;

    ~Impl() {
        currentDrawable = nil;
        if (framePool) {
            objc_autoreleasePoolPop(framePool);
            framePool = nullptr;
        }
        if (sg_isvalid()) sg_shutdown();
        if (metalView) SDL_Metal_DestroyView(metalView);
    }
};

namespace {

void playerSokolLog(const char* tag, uint32_t level, uint32_t item,
                    const char* msg, uint32_t line, const char* file, void*) {
    SPDLOG_LOGGER_CALL(spdlog::default_logger().get(),
        level <= 1 ? spdlog::level::err : spdlog::level::warn,
        "player-sokol[{}] {}({},{}): {}",
        tag ? tag : "?", file ? file : "?", line, item, msg ? msg : "");
}

} // namespace

uint64_t SokolSurface::windowFlags() { return SDL_WINDOW_METAL; }

SokolSurface::SokolSurface(SDL_Window* window)
    : m_(std::make_unique<Impl>()) {
    m_->window = window;
    if (!window) return;

    m_->metalView = SDL_Metal_CreateView(window);
    if (!m_->metalView) {
        SPDLOG_ERROR("SokolSurface: SDL_Metal_CreateView failed: {}", SDL_GetError());
        return;
    }
    m_->layer = (__bridge CAMetalLayer*)SDL_Metal_GetLayer(m_->metalView);
    m_->device = MTLCreateSystemDefaultDevice();
    if (!m_->layer || !m_->device) {
        SPDLOG_ERROR("SokolSurface: Metal layer/device unavailable");
        return;
    }
    m_->layer.device = m_->device;
    m_->layer.pixelFormat = MTLPixelFormatBGRA8Unorm;
    // Keep readable in dev/player builds so parity oracle (🎯T204.7) can blit-readback.
    m_->layer.framebufferOnly = NO;

#if !TARGET_OS_OSX
    {
        CGFloat black[] = {0.f, 0.f, 0.f, 1.f};
        CGColorSpaceRef cs = CGColorSpaceCreateDeviceRGB();
        CGColorRef blackCG = CGColorCreate(cs, black);
        m_->layer.backgroundColor = blackCG;
        m_->layer.opaque = YES;
        CGColorRelease(blackCG);
        CGColorSpaceRelease(cs);
        UIView* uiView = (__bridge UIView*)m_->metalView;
        for (UIView* v = uiView; v != nil; v = v.superview) {
            v.backgroundColor = [UIColor blackColor];
            v.opaque = YES;
        }
        if (uiView.window) uiView.window.backgroundColor = [UIColor blackColor];
    }
#endif

    int pxW = 0, pxH = 0;
    if (SDL_GetWindowSizeInPixels(window, &pxW, &pxH) && pxW > 0 && pxH > 0) {
        m_->width = pxW;
        m_->height = pxH;
    }
    m_->layer.drawableSize = CGSizeMake(m_->width, m_->height);

    sg_desc desc{};
    desc.environment.defaults.color_format = SG_PIXELFORMAT_BGRA8;
    desc.environment.defaults.depth_format = SG_PIXELFORMAT_NONE;
    desc.environment.defaults.sample_count = 1;
    desc.environment.metal.device = (__bridge const void*)m_->device;
    desc.logger.func = playerSokolLog;
    desc.image_pool_size = 2048;
    desc.view_pool_size = 4096;
    desc.buffer_pool_size = 1024;
    desc.shader_pool_size = 256;
    desc.pipeline_pool_size = 256;
    desc.sampler_pool_size = 256;
    sg_setup(&desc);
    m_->ok = sg_isvalid();
    if (!m_->ok) {
        SPDLOG_ERROR("SokolSurface: sg_setup failed");
        return;
    }
    SPDLOG_INFO("SokolSurface: {}x{} Metal ({}) backend={}",
                m_->width, m_->height, [[m_->device name] UTF8String],
                int(sg_query_backend()));
}

SokolSurface::~SokolSurface() = default;

bool SokolSurface::valid() const { return m_->ok && sg_isvalid(); }
int SokolSurface::width() const { return m_->width; }
int SokolSurface::height() const { return m_->height; }
SDL_Window* SokolSurface::window() const { return m_->window; }

bool SokolSurface::acquireSwapchain(sg_swapchain& sc) {
    if (!valid()) return false;
    if (m_->framePool) {
        m_->currentDrawable = nil;
        objc_autoreleasePoolPop(m_->framePool);
        m_->framePool = nullptr;
    }
    m_->framePool = objc_autoreleasePoolPush();
    int pxW = 0, pxH = 0;
    if (SDL_GetWindowSizeInPixels(m_->window, &pxW, &pxH) && pxW > 0 && pxH > 0 &&
        (pxW != m_->width || pxH != m_->height)) {
        m_->width = pxW;
        m_->height = pxH;
        m_->layer.drawableSize = CGSizeMake(pxW, pxH);
    }
    if (m_->width <= 0 || m_->height <= 0) {
        objc_autoreleasePoolPop(m_->framePool);
        m_->framePool = nullptr;
        return false;
    }

    m_->currentDrawable = [m_->layer nextDrawable];
    if (!m_->currentDrawable) {
        SPDLOG_WARN("SokolSurface: nextDrawable nil");
        objc_autoreleasePoolPop(m_->framePool);
        m_->framePool = nullptr;
        return false;
    }
    sc = {};
    sc.width = m_->width;
    sc.height = m_->height;
    sc.sample_count = 1;
    sc.color_format = SG_PIXELFORMAT_BGRA8;
    sc.depth_format = SG_PIXELFORMAT_NONE;
    sc.metal.current_drawable = (__bridge const void*)m_->currentDrawable;
    return true;
}

void SokolSurface::presentFrame(bool /*rendered*/) {
    if (m_->currentDrawable && m_->captureSink) {
        auto sink = std::move(m_->captureSink);
        m_->captureSink = nullptr;
        id<MTLTexture> src = m_->currentDrawable.texture;
        const NSUInteger w = src.width, h = src.height;
        MTLTextureDescriptor* desc =
            [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatBGRA8Unorm
                                                               width:w height:h mipmapped:NO];
        desc.storageMode = MTLStorageModeShared;
        desc.usage = MTLTextureUsageShaderRead;
        id<MTLTexture> dst = [m_->device newTextureWithDescriptor:desc];
        if (!m_->captureQueue) {
            m_->captureQueue = (__bridge id<MTLCommandQueue>)sg_mtl_command_queue();
        }
        id<MTLCommandBuffer> cb = [m_->captureQueue commandBuffer];
        id<MTLBlitCommandEncoder> blit = [cb blitCommandEncoder];
        [blit copyFromTexture:src sourceSlice:0 sourceLevel:0
                 sourceOrigin:MTLOriginMake(0, 0, 0) sourceSize:MTLSizeMake(w, h, 1)
                    toTexture:dst destinationSlice:0 destinationLevel:0
            destinationOrigin:MTLOriginMake(0, 0, 0)];
        [blit endEncoding];
        [cb commit];
        [cb waitUntilCompleted];

        std::vector<uint8_t> bgra(static_cast<size_t>(w) * h * 4);
        [dst getBytes:bgra.data() bytesPerRow:w * 4
           fromRegion:MTLRegionMake2D(0, 0, w, h) mipmapLevel:0];
#if !__has_feature(objc_arc)
        [dst release];
#endif
        std::vector<uint8_t> rgba(bgra.size());
        for (size_t i = 0, n = static_cast<size_t>(w) * h; i < n; ++i) {
            rgba[i * 4 + 0] = bgra[i * 4 + 2];
            rgba[i * 4 + 1] = bgra[i * 4 + 1];
            rgba[i * 4 + 2] = bgra[i * 4 + 0];
            rgba[i * 4 + 3] = bgra[i * 4 + 3];
        }
        sink(rgba.data(), static_cast<int>(w), static_cast<int>(h));
    }
    m_->currentDrawable = nil;
    if (m_->framePool) {
        objc_autoreleasePoolPop(m_->framePool);
        m_->framePool = nullptr;
    }
}


// ge 🎯T240: kTexFmtAstcLarge only when every ASTC block size past 4x4 is
// sampleable, so a server can use any of them.
static bool allLargeAstcSampleable() {
    for (int f = SG_PIXELFORMAT_ASTC_4x4_SRGBA + 1; f <= SG_PIXELFORMAT_ASTC_12x12_SRGBA; ++f)
        if (!sg_query_pixelformat(static_cast<sg_pixel_format>(f)).sample) return false;
    return true;
}

void SokolSurface::fillCapabilities(wire::PlayerCapabilities& out) const {
    out = wire::PlayerCapabilities{};
    out.magic = wire::kPlayerCapsMagic;
    out.version = wire::kPlayerCapsVersion;
    out.transports = wire::kTransportBitH264;
    if (!valid()) return;

    const sg_backend b = sg_query_backend();
    switch (b) {
    case SG_BACKEND_METAL_MACOS:
        out.sokolBackend = wire::kSokolBackendMetalMacOS;
        out.shaderFormats = wire::kShaderFmtMetalMacOS;
        out.transports |= wire::kTransportBitCommandStream;
        break;
    case SG_BACKEND_METAL_IOS:
        out.sokolBackend = wire::kSokolBackendMetalIOS;
        out.shaderFormats = wire::kShaderFmtMetalIOS;
        out.transports |= wire::kTransportBitCommandStream;
        break;
    case SG_BACKEND_METAL_SIMULATOR:
        out.sokolBackend = wire::kSokolBackendMetalSimulator;
        out.shaderFormats = wire::kShaderFmtMetalSimulator;
        out.transports |= wire::kTransportBitCommandStream;
        break;
    default:
        break;
    }

    uint32_t tex = wire::kTexFmtNone;
    if (sg_query_pixelformat(SG_PIXELFORMAT_ASTC_4x4_RGBA).sample) tex |= wire::kTexFmtAstc;
    if (sg_query_pixelformat(SG_PIXELFORMAT_ETC2_RGBA8).sample)    tex |= wire::kTexFmtEtc2;
    if (sg_query_pixelformat(SG_PIXELFORMAT_EAC_R11).sample)       tex |= wire::kTexFmtEacR11;
    if (allLargeAstcSampleable())                                   tex |= wire::kTexFmtAstcLarge;
    out.textureFormats = tex;
}

void SokolSurface::onBackground() {}
void SokolSurface::onForeground() { m_->currentDrawable = nil; }
void SokolSurface::onResize(int pxW, int pxH) {
    if (pxW > 0 && pxH > 0) {
        m_->width = pxW;
        m_->height = pxH;
        if (m_->layer) m_->layer.drawableSize = CGSizeMake(pxW, pxH);
    }
}

void SokolSurface::captureNextFrame(CaptureSink sink) {
    m_->captureSink = std::move(sink);
}

} // namespace spyder

// 🎯T220 GPU frame time (needs this TU's sokol IMPL state).
#include "GpuTimerMetal_apple.inc"
