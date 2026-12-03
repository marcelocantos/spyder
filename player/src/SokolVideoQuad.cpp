// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include <player/SokolVideoQuad.h>

#include "shaders/player_video.h"

#include <algorithm>
#include <cstring>

namespace spyder {

namespace {

void packRows(const uint8_t* src, int stride, int rowBytes, int rows,
              std::vector<uint8_t>& out) {
    out.resize(static_cast<size_t>(rowBytes) * static_cast<size_t>(rows));
    if (stride == rowBytes) {
        std::memcpy(out.data(), src, out.size());
    } else {
        for (int y = 0; y < rows; ++y) {
            std::memcpy(out.data() + static_cast<size_t>(y) * rowBytes,
                        src + static_cast<size_t>(y) * stride,
                        static_cast<size_t>(rowBytes));
        }
    }
}

} // namespace

SokolVideoQuad::~SokolVideoQuad() { destroy(); }

void SokolVideoQuad::destroyPlanes() {
    if (sg_isvalid()) {
        for (int i = 0; i < 3; ++i) {
            if (views_[i].id != SG_INVALID_ID) sg_destroy_view(views_[i]);
            if (planes_[i].id != SG_INVALID_ID) sg_destroy_image(planes_[i]);
        }
    }
    for (int i = 0; i < 3; ++i) {
        views_[i] = {};
        planes_[i] = {};
    }
    texW_ = texH_ = 0;
    hasFrame_ = false;
}

void SokolVideoQuad::destroy() {
    destroyPlanes();
    if (sg_isvalid()) {
        if (dummyView_.id != SG_INVALID_ID) sg_destroy_view(dummyView_);
        if (dummyImg_.id != SG_INVALID_ID) sg_destroy_image(dummyImg_);
        if (smp_.id != SG_INVALID_ID) sg_destroy_sampler(smp_);
        if (pip_.id != SG_INVALID_ID) sg_destroy_pipeline(pip_);
        if (shader_.id != SG_INVALID_ID) sg_destroy_shader(shader_);
    }
    dummyView_ = {};
    dummyImg_ = {};
    smp_ = {};
    pip_ = {};
    shader_ = {};
}

void SokolVideoQuad::ensurePipeline() {
    if (pip_.id != SG_INVALID_ID || !sg_isvalid()) return;
    shader_ = sg_make_shader(player_video_shader_desc(sg_query_backend()));
    sg_pipeline_desc pd{};
    pd.shader = shader_;
    pd.primitive_type = SG_PRIMITIVETYPE_TRIANGLES;
    pd.cull_mode = SG_CULLMODE_NONE;
    pd.label = "player.video.pip";
    pip_ = sg_make_pipeline(&pd);

    sg_sampler_desc sd{};
    sd.min_filter = SG_FILTER_LINEAR;
    sd.mag_filter = SG_FILTER_LINEAR;
    sd.wrap_u = SG_WRAP_CLAMP_TO_EDGE;
    sd.wrap_v = SG_WRAP_CLAMP_TO_EDGE;
    smp_ = sg_make_sampler(&sd);

    const uint8_t px[4] = {0, 0, 0, 255};
    sg_image_desc id{};
    id.width = 1;
    id.height = 1;
    id.pixel_format = SG_PIXELFORMAT_RGBA8;
    id.data.mip_levels[0] = {px, sizeof(px)};
    dummyImg_ = sg_make_image(&id);
    sg_view_desc vd{};
    vd.texture.image = dummyImg_;
    dummyView_ = sg_make_view(&vd);
}

void SokolVideoQuad::upload(const VideoFrame& frame) {
    if (!sg_isvalid() || frame.width <= 0 || frame.height <= 0 || !frame.planes[0]) return;
    ensurePipeline();

    if (texW_ != frame.width || texH_ != frame.height || fmt_ != frame.format) {
        destroyPlanes();
        texW_ = frame.width;
        texH_ = frame.height;
        fmt_ = frame.format;

        auto makePlane = [](int w, int h, sg_pixel_format pf, sg_image& img, sg_view& view) {
            sg_image_desc id{};
            id.width = w;
            id.height = h;
            id.pixel_format = pf;
            id.usage.stream_update = true;
            img = sg_make_image(&id);
            sg_view_desc vd{};
            vd.texture.image = img;
            view = sg_make_view(&vd);
        };

        if (fmt_ == VideoFrame::Format::BGRA) {
            makePlane(texW_, texH_, SG_PIXELFORMAT_RGBA8, planes_[0], views_[0]);
        } else if (fmt_ == VideoFrame::Format::NV12) {
            makePlane(texW_, texH_, SG_PIXELFORMAT_R8, planes_[0], views_[0]);
            makePlane((texW_ + 1) / 2, (texH_ + 1) / 2, SG_PIXELFORMAT_RG8, planes_[1], views_[1]);
        } else {
            makePlane(texW_, texH_, SG_PIXELFORMAT_R8, planes_[0], views_[0]);
            makePlane((texW_ + 1) / 2, (texH_ + 1) / 2, SG_PIXELFORMAT_R8, planes_[1], views_[1]);
            makePlane((texW_ + 1) / 2, (texH_ + 1) / 2, SG_PIXELFORMAT_R8, planes_[2], views_[2]);
        }
    }

    auto updatePlane = [](sg_image img, const std::vector<uint8_t>& buf) {
        sg_image_data d{};
        d.mip_levels[0] = {buf.data(), buf.size()};
        sg_update_image(img, &d);
    };

    if (fmt_ == VideoFrame::Format::BGRA) {
        packRows(frame.planes[0], frame.strides[0], texW_ * 4, texH_, scratch_[0]);
        // Swizzle BGRA -> RGBA so both Metal and GLES/Vulkan sample identically.
        auto& p = scratch_[0];
        for (size_t i = 0; i + 3 < p.size(); i += 4) std::swap(p[i], p[i + 2]);
        updatePlane(planes_[0], scratch_[0]);
    } else if (fmt_ == VideoFrame::Format::NV12) {
        if (!frame.planes[1]) return;
        packRows(frame.planes[0], frame.strides[0], texW_, texH_, scratch_[0]);
        packRows(frame.planes[1], frame.strides[1], ((texW_ + 1) / 2) * 2, (texH_ + 1) / 2, scratch_[1]);
        updatePlane(planes_[0], scratch_[0]);
        updatePlane(planes_[1], scratch_[1]);
    } else {
        if (!frame.planes[1] || !frame.planes[2]) return;
        packRows(frame.planes[0], frame.strides[0], texW_, texH_, scratch_[0]);
        packRows(frame.planes[1], frame.strides[1], (texW_ + 1) / 2, (texH_ + 1) / 2, scratch_[1]);
        packRows(frame.planes[2], frame.strides[2], (texW_ + 1) / 2, (texH_ + 1) / 2, scratch_[2]);
        updatePlane(planes_[0], scratch_[0]);
        updatePlane(planes_[1], scratch_[1]);
        updatePlane(planes_[2], scratch_[2]);
    }
    hasFrame_ = true;
}

void SokolVideoQuad::draw(const sg_swapchain& sc) {
    if (!hasFrame_ || !sg_isvalid() || pip_.id == SG_INVALID_ID) return;
    sg_pass pass{};
    pass.action.colors[0].load_action = SG_LOADACTION_CLEAR;
    pass.action.colors[0].store_action = SG_STOREACTION_STORE;
    pass.action.colors[0].clear_value = {0.f, 0.f, 0.f, 1.f};
    pass.swapchain = sc;
    sg_begin_pass(&pass);

    const float ww = float(sc.width);
    const float wh = float(sc.height);
    const bool rot = (ww > wh) && (texH_ > texW_);
    const float srcW = rot ? float(texH_) : float(texW_);
    const float srcH = rot ? float(texW_) : float(texH_);
    const float scale = std::min(ww / std::max(srcW, 1.f), wh / std::max(srcH, 1.f));
    const float visW = srcW * scale;
    const float visH = srcH * scale;
    const float nx = (ww > 0.f) ? (visW / ww) : 1.f;
    const float ny = (wh > 0.f) ? (visH / wh) : 1.f;

    vs_params_t vp{};
    vp.u_rect[0] = -nx; vp.u_rect[1] = -ny;
    vp.u_rect[2] =  nx; vp.u_rect[3] =  ny;
    vp.u_uv[0] = rot ? 1.f : 0.f;

    fs_params_t fp{};
    fp.u_mode[0] = (fmt_ == VideoFrame::Format::BGRA) ? 0.f
                 : (fmt_ == VideoFrame::Format::NV12) ? 1.f : 2.f;

    sg_bindings binds{};
    binds.views[VIEW_tex0] = views_[0];
    binds.views[VIEW_tex1] = (views_[1].id != SG_INVALID_ID) ? views_[1] : dummyView_;
    binds.views[VIEW_tex2] = (views_[2].id != SG_INVALID_ID) ? views_[2] : dummyView_;
    binds.samplers[SMP_smp] = smp_;

    sg_apply_pipeline(pip_);
    sg_apply_bindings(&binds);
    sg_apply_uniforms(UB_vs_params, sg_range{&vp, sizeof(vp)});
    sg_apply_uniforms(UB_fs_params, sg_range{&fp, sizeof(fp)});
    sg_draw(0, 6, 1);

    sg_end_pass();
    sg_commit();
}

} // namespace spyder
