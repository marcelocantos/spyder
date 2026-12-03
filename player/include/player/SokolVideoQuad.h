// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// SokolVideoQuad — presents decoded H.264 VideoFrames (BGRA/NV12/IYUV) inside
// the player's sokol_gfx swapchain (🎯T256). Eliminates SDL_Renderer conflicts
// so H.264 fallback and SP2S replay share the exact same GPU surface.
#pragma once

#include <player/VideoDecoder.h>
#include "sokol_gfx.h"

#include <cstdint>
#include <vector>

namespace spyder {

class SokolVideoQuad {
public:
    SokolVideoQuad() = default;
    ~SokolVideoQuad();

    SokolVideoQuad(const SokolVideoQuad&) = delete;
    SokolVideoQuad& operator=(const SokolVideoQuad&) = delete;

    void upload(const VideoFrame& frame);
    bool hasFrame() const { return hasFrame_; }
    void draw(const sg_swapchain& sc);
    void destroy();

private:
    void ensurePipeline();
    void destroyPlanes();

    sg_shader shader_{};
    sg_pipeline pip_{};
    sg_sampler smp_{};
    sg_image dummyImg_{};
    sg_view dummyView_{};

    sg_image planes_[3]{};
    sg_view views_[3]{};
    VideoFrame::Format fmt_ = VideoFrame::Format::BGRA;
    int texW_ = 0;
    int texH_ = 0;
    bool hasFrame_ = false;
    std::vector<uint8_t> scratch_[3];
};

} // namespace spyder
