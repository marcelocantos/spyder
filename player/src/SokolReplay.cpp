// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include <player/SokolReplay.h>

#include <player/CmdStreamSg.h>

#include "PerfGpu.h"

#include <spdlog/spdlog.h>

#include <algorithm>
#include <cmath>
#include <vector>

namespace spyder {

namespace {

uint64_t appendKey(uint32_t bufId, int32_t expectedOff) {
    return (uint64_t(bufId) << 32) | uint32_t(expectedOff);
}

// Compute aspect-fit rect inside (sw, sh) when contentW×contentH differs from swapchain.
void fitRect(int sw, int sh, uint16_t cw, uint16_t ch,
             float& ox, float& oy, float& ow, float& oh) {
    if (cw == 0 || ch == 0 || (cw == sw && ch == sh)) {
        ox = 0.f; oy = 0.f; ow = float(sw); oh = float(sh);
        return;
    }
    const float ca = float(cw) / float(ch);
    const float wa = float(sw) / float(std::max(sh, 1));
    if (std::fabs(ca - wa) <= 0.005f) {
        ox = 0.f; oy = 0.f; ow = float(sw); oh = float(sh);
        return;
    }
    if (ca > wa) {
        ow = float(sw);
        oh = float(sw) / ca;
        ox = 0.f;
        oy = (float(sh) - oh) * 0.5f;
    } else {
        oh = float(sh);
        ow = float(sh) * ca;
        ox = (float(sw) - ow) * 0.5f;
        oy = 0.f;
    }
}

} // namespace

SokolReplay::SokolReplay(cmdstream::Cache* cache) : cache_(cache) {}

SokolReplay::~SokolReplay() { reset(); }

void SokolReplay::reset() {
    if (sg_isvalid()) {
        for (auto& kv : pipelines_) sg_destroy_pipeline(kv.second);
        for (auto& kv : shaders_)   sg_destroy_shader(kv.second);
        for (auto& kv : views_)     sg_destroy_view(kv.second);
        for (auto& kv : samplers_)  sg_destroy_sampler(kv.second);
        for (auto& kv : images_)    sg_destroy_image(kv.second);
        for (auto& kv : buffers_)   sg_destroy_buffer(kv.second);
    }
    warnedUnknownUpload_ = false;
    pipelines_.clear();
    shaders_.clear();
    views_.clear();
    samplers_.clear();
    images_.clear();
    buffers_.clear();
    appendOffsetRemap_.clear();
    pendingBufUpdates_.clear();
    bufUpdatedThisFrame_.clear();
    pendingImgUpdates_.clear();
    imgUpdatedThisFrame_.clear();
}

// The append cursor and update limits belong to a sokol frame, which
// can span packets. Advance them and forget their wire state together.
void SokolReplay::commitFrame() {
    sg_commit();
    perfgpu::afterCommit();
    appendOffsetRemap_.clear();
    bufUpdatedThisFrame_.clear();
    imgUpdatedThisFrame_.clear();
}

void SokolReplay::flushPendingBuffer(uint32_t srvId) {
    auto pit = pendingBufUpdates_.find(srvId);
    if (pit == pendingBufUpdates_.end()) return;
    if (bufUpdatedThisFrame_.contains(srvId)) return;  // next frame
    if (auto it = buffers_.find(srvId); it != buffers_.end() && !pit->second.empty()) {
        sg_update_buffer(it->second, sg_range{pit->second.data(), pit->second.size()});
        bufUpdatedThisFrame_.insert(srvId);
    }
    pendingBufUpdates_.erase(pit);
}

bool SokolReplay::updateImage(uint32_t id, const sg_image_data& data) {
    auto it = images_.find(id);
    if (it == images_.end()) return true;  // Discard stale uploads like buffers.
    sg_image& image = it->second;
    if (!imgUpdatedThisFrame_.insert(id).second) {
        // Older recorders can restore and then overwrite one wire image
        // across passes. Keep the earlier draw's storage intact. Only
        // texture views can reference a dynamic or stream image.
        auto desc = sg_query_image_desc(image);
        sg_image fresh = sg_make_image(desc);
        if (sg_query_image_state(fresh) != SG_RESOURCESTATE_VALID) {
            sg_destroy_image(fresh);
            return false;
        }
        // Stage the replacement so a pool allocation failure cannot leave
        // half the bindings pointing at a destroyed image.
        std::vector<std::pair<sg_view*, sg_view>> replacements;
        for (auto& [viewId, view] : views_) {
            if (sg_query_view_type(view) != SG_VIEWTYPE_TEXTURE ||
                sg_query_view_image(view).id != image.id) continue;
            auto vd = sg_query_view_desc(view);
            vd.texture.image = fresh;
            sg_view next = sg_make_view(vd);
            if (sg_query_view_state(next) != SG_RESOURCESTATE_VALID) {
                sg_destroy_view(next);
                for (auto& pair : replacements) sg_destroy_view(pair.second);
                sg_destroy_image(fresh);
                return false;
            }
            replacements.emplace_back(&view, next);
        }
        for (auto& [old, next] : replacements) {
            sg_destroy_view(*old);
            *old = next;
        }
        sg_destroy_image(image);
        image = fresh;
    }
    sg_update_image(image, data);
    return true;
}

bool SokolReplay::flushPendingUpdates() {
    for (auto pit = pendingBufUpdates_.begin(); pit != pendingBufUpdates_.end();) {
        if (bufUpdatedThisFrame_.contains(pit->first)) {
            ++pit;  // already updated this sokol frame; apply after the commit
            continue;
        }
        if (auto it = buffers_.find(pit->first); it != buffers_.end() && !pit->second.empty()) {
            sg_update_buffer(it->second, sg_range{pit->second.data(), pit->second.size()});
            bufUpdatedThisFrame_.insert(pit->first);
        }
        pit = pendingBufUpdates_.erase(pit);
    }
    for (auto& kv : pendingImgUpdates_) {
        if (!kv.second.empty()) {
            sg_image_data data{};
            for (size_t i = 0; i < kv.second.size() && i < SG_MAX_MIPMAPS; ++i) {
                if (!kv.second[i].empty()) {
                    data.mip_levels[i] = sg_range{kv.second[i].data(), kv.second[i].size()};
                }
            }
            if (!updateImage(kv.first, data)) return false;
        }
    }
    pendingImgUpdates_.clear();
    return true;
}

bool SokolReplay::replay(std::span<const uint8_t> sp2sPayload,
                         const sg_swapchain& swapchain,
                         bool applyDraws,
                         FrameInfo& outInfo) {
    outInfo = FrameInfo{};
    if (!cache_ || !sg_isvalid()) return false;

    struct Ctx {
        SokolReplay* self = nullptr;
        const sg_swapchain* sc = nullptr;
        bool applyDraws = true;
        FrameInfo* info = nullptr;
        bool inSwapchainPass = false;
        bool inAnyPass = false;
        bool isGles = false;
        float lbX = 0.f, lbY = 0.f, lbW = 0.f, lbH = 0.f;
        bool needLetterbox = false;
    } ctx;
    ctx.self = this;
    ctx.sc = &swapchain;
    ctx.applyDraws = applyDraws;
    ctx.info = &outInfo;
    ctx.isGles = (sg_query_backend() == SG_BACKEND_GLES3);

    cmdstream::Reader reader(cache_);
    const bool ok = !sp2sPayload.empty() && reader.decode(
        sp2sPayload,
        [](cmdstream::Op op, cmdstream::Reader::Cursor& c, void* user) -> bool {
            using namespace cmdstream;
            auto* cx = static_cast<Ctx*>(user);
            auto* self = cx->self;
            ++cx->info->opCount;

            auto skipUnknownUpload = [self](const char* kind, uint32_t id) {
                if (!self->warnedUnknownUpload_) {
                    SPDLOG_WARN("SokolReplay: skipping upload for unknown {} {} (further warnings suppressed)", kind, id);
                    self->warnedUnknownUpload_ = true;
                }
                return true;
            };
            switch (op) {
            case Op::Blob:
            case Op::BlobRef:
            case Op::BlobChunk:
            case Op::FrameEnd:
            case Op::End:
                return true;

            case Op::FrameBegin: {
                cx->info->seq = c.u32();
                (void)c.u8(); // flags
                cx->info->contentW = c.u16();
                cx->info->contentH = c.u16();
                if (!c.ok) return false;
                fitRect(cx->sc->width, cx->sc->height,
                        cx->info->contentW, cx->info->contentH,
                        cx->lbX, cx->lbY, cx->lbW, cx->lbH);
                cx->needLetterbox =
                    (cx->info->contentW > 0 && cx->info->contentH > 0) &&
                    (std::fabs(cx->lbX) > 0.5f || std::fabs(cx->lbY) > 0.5f ||
                     std::fabs(cx->lbW - float(cx->sc->width)) > 0.5f ||
                     std::fabs(cx->lbH - float(cx->sc->height)) > 0.5f);
                self->appendOffsetRemap_.clear();
                return true;
            }

            case Op::SgMakeBuffer: {
                uint32_t id = 0;
                sg_buffer_desc d{};
                std::vector<uint8_t> data;
                if (!readSgMakeBuffer(c, *self->cache_, id, d, data)) return false;
                if (auto it = self->buffers_.find(id); it != self->buffers_.end()) {
                    sg_destroy_buffer(it->second);
                }
                sg_buffer h = sg_make_buffer(&d);
                if (h.id == SG_INVALID_ID) {
                    SPDLOG_ERROR("SokolReplay: sg_make_buffer failed (srv id={})", id);
                    return false;
                }
                self->buffers_[id] = h;
                self->bufUpdatedThisFrame_.erase(id);
                self->pendingBufUpdates_.erase(id);
                return true;
            }
            case Op::SgDestroyBuffer: {
                const uint32_t id = c.u32();
                if (!c.ok) return false;
                self->bufUpdatedThisFrame_.erase(id);
                self->pendingBufUpdates_.erase(id);
                if (auto it = self->buffers_.find(id); it != self->buffers_.end()) {
                    sg_destroy_buffer(it->second);
                    self->buffers_.erase(it);
                }
                return true;
            }
            case Op::SgUpdateBuffer: {
                uint32_t id = 0;
                std::span<const uint8_t> data;
                if (!readSgUpdateBuffer(c, id, data)) return false;
                if (!self->buffers_.contains(id)) return skipUnknownUpload("buffer", id);
                if (!data.empty()) {
                    self->pendingBufUpdates_[id].assign(data.begin(), data.end());
                }
                return true;
            }
            case Op::SgAppendBuffer: {
                uint32_t id = 0;
                int32_t expectedOff = 0;
                std::span<const uint8_t> data;
                if (!readSgAppendBuffer(c, id, expectedOff, data)) return false;
                if (cx->applyDraws) {
                    if (auto it = self->buffers_.find(id); it != self->buffers_.end() && !data.empty()) {
                        const int actualOff = sg_append_buffer(
                            it->second, sg_range{data.data(), data.size()});
                        self->appendOffsetRemap_[appendKey(it->second.id, expectedOff)] = actualOff;
                    }
                }
                return true;
            }

            case Op::SgMakeImage: {
                uint32_t id = 0;
                sg_image_desc d{};
                std::vector<std::vector<uint8_t>> mips;
                if (!readSgMakeImage(c, *self->cache_, id, d, mips)) return false;
                if (cx->isGles && d.pixel_format == SG_PIXELFORMAT_BGRA8) {
                    d.pixel_format = SG_PIXELFORMAT_RGBA8;
                }
                // A format this sokol does not know, or a compressed format this
                // GPU cannot sample, would abort inside sokol: refuse the image
                // instead (ge 🎯T240).
                const bool unknownFmt = int(d.pixel_format) < 0 ||
                                        int(d.pixel_format) >= int(_SG_PIXELFORMAT_NUM);
                const bool concrete = !unknownFmt && int(d.pixel_format) > int(SG_PIXELFORMAT_NONE);
                if (unknownFmt || (concrete && sg_query_pixelformat(d.pixel_format).compressed &&
                                   !sg_query_pixelformat(d.pixel_format).sample)) {
                    SPDLOG_ERROR("SokolReplay: image srv id={} has pixel format {} this glass "
                                 "cannot sample ({}x{}) — refused",
                                 id, int(d.pixel_format), d.width, d.height);
                    return false;
                }
                if (auto it = self->images_.find(id); it != self->images_.end()) {
                    sg_destroy_image(it->second);
                }
                sg_image h = sg_make_image(&d);
                if (h.id == SG_INVALID_ID) {
                    SPDLOG_ERROR("SokolReplay: sg_make_image failed (srv id={} {}x{} fmt={})",
                                 id, d.width, d.height, int(d.pixel_format));
                    return false;
                }
                self->images_[id] = h;
                self->imgUpdatedThisFrame_.erase(id);
                self->pendingImgUpdates_.erase(id);
                return true;
            }
            case Op::SgDestroyImage: {
                const uint32_t id = c.u32();
                if (!c.ok) return false;
                self->imgUpdatedThisFrame_.erase(id);
                self->pendingImgUpdates_.erase(id);
                if (auto it = self->images_.find(id); it != self->images_.end()) {
                    sg_destroy_image(it->second);
                    self->images_.erase(it);
                }
                return true;
            }
            case Op::SgUpdateImage: {
                uint32_t id = 0;
                sg_image_data data{};
                if (!readSgUpdateImage(c, id, data)) return false;
                // Legacy recorders could emit uploads without a corresponding make.
                if (!self->images_.contains(id)) return skipUnknownUpload("image", id);
                std::vector<std::vector<uint8_t>> mips;
                int maxMip = 0;
                for (int i = 0; i < SG_MAX_MIPMAPS; ++i) {
                    if (data.mip_levels[i].ptr && data.mip_levels[i].size > 0) maxMip = i + 1;
                }
                if (!maxMip) return true;
                if (cx->inAnyPass) return self->updateImage(id, data);
                mips.resize(static_cast<size_t>(maxMip));
                for (int i = 0; i < maxMip; ++i) {
                    if (data.mip_levels[i].ptr && data.mip_levels[i].size > 0) {
                        const auto* p = static_cast<const uint8_t*>(data.mip_levels[i].ptr);
                        mips[i].assign(p, p + data.mip_levels[i].size);
                    }
                }
                self->pendingImgUpdates_[id] = std::move(mips);
                return true;
            }

            case Op::SgMakeSampler: {
                uint32_t id = 0;
                sg_sampler_desc d{};
                if (!readSgMakeSampler(c, id, d)) return false;
                if (auto it = self->samplers_.find(id); it != self->samplers_.end()) {
                    sg_destroy_sampler(it->second);
                }
                sg_sampler h = sg_make_sampler(&d);
                if (h.id == SG_INVALID_ID) return false;
                self->samplers_[id] = h;
                return true;
            }
            case Op::SgDestroySampler: {
                const uint32_t id = c.u32();
                if (!c.ok) return false;
                if (auto it = self->samplers_.find(id); it != self->samplers_.end()) {
                    sg_destroy_sampler(it->second);
                    self->samplers_.erase(it);
                }
                return true;
            }

            case Op::SgMakeView: {
                uint32_t id = 0;
                sg_view_desc d{};
                if (!readSgMakeView(c, id, d)) return false;
                auto remapImg = [&](sg_image& img) -> bool {
                    if (img.id == SG_INVALID_ID) return true;
                    auto it = self->images_.find(img.id);
                    if (it == self->images_.end()) return false;
                    img = it->second;
                    return true;
                };
                auto remapBuf = [&](sg_buffer& buf) -> bool {
                    if (buf.id == SG_INVALID_ID) return true;
                    auto it = self->buffers_.find(buf.id);
                    if (it == self->buffers_.end()) return false;
                    buf = it->second;
                    return true;
                };
                if (!remapImg(d.texture.image) ||
                    !remapBuf(d.storage_buffer.buffer) ||
                    !remapImg(d.storage_image.image) ||
                    !remapImg(d.color_attachment.image) ||
                    !remapImg(d.resolve_attachment.image) ||
                    !remapImg(d.depth_stencil_attachment.image)) {
                    SPDLOG_ERROR("SokolReplay: sg_make_view target missing (srv id={})", id);
                    return false;
                }
                if (auto it = self->views_.find(id); it != self->views_.end()) {
                    sg_destroy_view(it->second);
                }
                sg_view h = sg_make_view(&d);
                if (h.id == SG_INVALID_ID) {
                    SPDLOG_ERROR("SokolReplay: sg_make_view failed (srv id={})", id);
                    return false;
                }
                self->views_[id] = h;
                return true;
            }
            case Op::SgDestroyView: {
                const uint32_t id = c.u32();
                if (!c.ok) return false;
                if (auto it = self->views_.find(id); it != self->views_.end()) {
                    sg_destroy_view(it->second);
                    self->views_.erase(it);
                }
                return true;
            }

            case Op::SgMakeShader: {
                uint32_t id = 0;
                uint8_t wb = 0;
                OwnedShaderDesc owned;
                if (!readSgMakeShader(c, *self->cache_, id, wb, owned)) return false;
                (void)wb;
                if (auto it = self->shaders_.find(id); it != self->shaders_.end()) {
                    sg_destroy_shader(it->second);
                }
                sg_shader h = sg_make_shader(&owned.desc);
                if (h.id == SG_INVALID_ID) {
                    SPDLOG_ERROR("SokolReplay: sg_make_shader failed (srv id={} label='{}')",
                                 id, owned.desc.label ? owned.desc.label : "");
                    return false;
                }
                self->shaders_[id] = h;
                return true;
            }
            case Op::SgDestroyShader: {
                const uint32_t id = c.u32();
                if (!c.ok) return false;
                if (auto it = self->shaders_.find(id); it != self->shaders_.end()) {
                    sg_destroy_shader(it->second);
                    self->shaders_.erase(it);
                }
                return true;
            }

            case Op::SgMakePipeline: {
                uint32_t id = 0;
                sg_pipeline_desc d{};
                if (!readSgMakePipeline(c, id, d)) return false;
                auto sit = self->shaders_.find(d.shader.id);
                if (sit == self->shaders_.end()) {
                    SPDLOG_ERROR("SokolReplay: sg_make_pipeline missing shader {}", d.shader.id);
                    return false;
                }
                d.shader = sit->second;
                if (cx->isGles) {
                    for (int i = 0; i < SG_MAX_COLOR_ATTACHMENTS; ++i) {
                        if (d.colors[i].pixel_format == SG_PIXELFORMAT_BGRA8) {
                            d.colors[i].pixel_format = SG_PIXELFORMAT_RGBA8;
                        }
                    }
                }
                if (auto it = self->pipelines_.find(id); it != self->pipelines_.end()) {
                    sg_destroy_pipeline(it->second);
                }
                sg_pipeline h = sg_make_pipeline(&d);
                if (h.id == SG_INVALID_ID) {
                    SPDLOG_ERROR("SokolReplay: sg_make_pipeline failed (srv id={})", id);
                    return false;
                }
                self->pipelines_[id] = h;
                return true;
            }
            case Op::SgDestroyPipeline: {
                const uint32_t id = c.u32();
                if (!c.ok) return false;
                if (auto it = self->pipelines_.find(id); it != self->pipelines_.end()) {
                    sg_destroy_pipeline(it->second);
                    self->pipelines_.erase(it);
                }
                return true;
            }

            case Op::SgBeginPass: {
                DecodedPass dp;
                if (!readSgBeginPass(c, dp)) return false;
                if (!cx->applyDraws) return true;
                if (!self->flushPendingUpdates()) return false;
                sg_pass p{};
                p.compute = dp.compute;
                p.action = dp.action;
                if (dp.isSwapchain) {
                    p.swapchain = *cx->sc;
                    cx->inSwapchainPass = true;
                    cx->info->hadSwapchainPass = true;
                } else if (!dp.compute) {
                    auto remapView = [&](sg_view& v) -> bool {
                        if (v.id == SG_INVALID_ID) return true;
                        auto it = self->views_.find(v.id);
                        if (it == self->views_.end()) return false;
                        v = it->second;
                        return true;
                    };
                    for (int i = 0; i < SG_MAX_COLOR_ATTACHMENTS; ++i) {
                        if (!remapView(dp.attachments.colors[i]) ||
                            !remapView(dp.attachments.resolves[i])) {
                            SPDLOG_ERROR("SokolReplay: offscreen pass missing color view");
                            return false;
                        }
                    }
                    if (!remapView(dp.attachments.depth_stencil)) {
                        SPDLOG_ERROR("SokolReplay: offscreen pass missing ds view");
                        return false;
                    }
                    p.attachments = dp.attachments;
                    cx->inSwapchainPass = false;
                }
                perfgpu::passBegun();  // 🎯T220: GPU timer starts outside the pass
                sg_begin_pass(&p);
                cx->inAnyPass = true;
                // When content aspect differs from swapchain (e.g. orientation-locked
                // game on Android large screen), default swapchain viewport to the
                // aspect-fitted letterbox rect.
                if (cx->inSwapchainPass && cx->needLetterbox) {
                    sg_apply_viewportf(cx->lbX, cx->lbY, cx->lbW, cx->lbH, true);
                    sg_apply_scissor_rectf(cx->lbX, cx->lbY, cx->lbW, cx->lbH, true);
                }
                return true;
            }
            case Op::SgEndPass:
                if (cx->applyDraws && cx->inAnyPass) {
                    sg_end_pass();
                }
                cx->inAnyPass = false;
                cx->inSwapchainPass = false;
                return true;
            case Op::SgCommit:
                if (cx->applyDraws) {
                    perfgpu::beforeCommit();  // 🎯T220 (GPU load + timer end)
                    self->commitFrame();
                    cx->info->committed = true;
                }
                return true;

            case Op::SgApplyViewport: {
                float x, y, w, h;
                bool otl;
                if (!readSgApplyViewport(c, x, y, w, h, otl)) return false;
                if (cx->applyDraws && cx->inAnyPass) {
                    if (cx->inSwapchainPass && cx->needLetterbox &&
                        cx->info->contentW > 0 && cx->info->contentH > 0) {
                        const float sx = cx->lbW / float(cx->info->contentW);
                        const float sy = cx->lbH / float(cx->info->contentH);
                        x = cx->lbX + x * sx;
                        y = cx->lbY + y * sy;
                        w = w * sx;
                        h = h * sy;
                    }
                    sg_apply_viewportf(x, y, w, h, otl);
                }
                return true;
            }
            case Op::SgApplyScissor: {
                float x, y, w, h;
                bool otl;
                if (!readSgApplyScissor(c, x, y, w, h, otl)) return false;
                if (cx->applyDraws && cx->inAnyPass) {
                    if (cx->inSwapchainPass && cx->needLetterbox &&
                        cx->info->contentW > 0 && cx->info->contentH > 0) {
                        const float sx = cx->lbW / float(cx->info->contentW);
                        const float sy = cx->lbH / float(cx->info->contentH);
                        x = cx->lbX + x * sx;
                        y = cx->lbY + y * sy;
                        w = w * sx;
                        h = h * sy;
                    }
                    sg_apply_scissor_rectf(x, y, w, h, otl);
                }
                return true;
            }
            case Op::SgApplyPipeline: {
                const uint32_t id = c.u32();
                if (!c.ok) return false;
                if (cx->applyDraws && cx->inAnyPass) {
                    auto it = self->pipelines_.find(id);
                    if (it == self->pipelines_.end()) return false;
                    sg_apply_pipeline(it->second);
                }
                return true;
            }
            case Op::SgApplyBindings: {
                sg_bindings b{};
                if (!readSgApplyBindings(c, b)) return false;
                if (cx->applyDraws && cx->inAnyPass) {
                    for (int i = 0; i < SG_MAX_VERTEXBUFFER_BINDSLOTS; ++i) {
                        if (b.vertex_buffers[i].id != SG_INVALID_ID) {
                            const uint32_t srvId = b.vertex_buffers[i].id;
                            // A buffer updated inside this pass (esfera2's UI) must
                            // hold its new data before the draw; on Vulkan an empty
                            // never-written buffer also fails sokol's in-pass
                            // access assertion.
                            self->flushPendingBuffer(srvId);
                            auto it = self->buffers_.find(srvId);
                            if (it == self->buffers_.end()) return false;
                            if (auto ait = self->appendOffsetRemap_.find(
                                    appendKey(it->second.id, b.vertex_buffer_offsets[i]));
                                ait != self->appendOffsetRemap_.end()) {
                                b.vertex_buffer_offsets[i] = ait->second;
                            }
                            b.vertex_buffers[i] = it->second;
                        }
                    }
                    if (b.index_buffer.id != SG_INVALID_ID) {
                        const uint32_t srvId = b.index_buffer.id;
                        self->flushPendingBuffer(srvId);
                        auto it = self->buffers_.find(srvId);
                        if (it == self->buffers_.end()) return false;
                        if (auto ait = self->appendOffsetRemap_.find(
                                appendKey(it->second.id, b.index_buffer_offset));
                            ait != self->appendOffsetRemap_.end()) {
                            b.index_buffer_offset = ait->second;
                        }
                        b.index_buffer = it->second;
                    }
                    for (int i = 0; i < SG_MAX_VIEW_BINDSLOTS; ++i) {
                        if (b.views[i].id != SG_INVALID_ID) {
                            auto it = self->views_.find(b.views[i].id);
                            if (it == self->views_.end()) return false;
                            b.views[i] = it->second;
                        }
                    }
                    for (int i = 0; i < SG_MAX_SAMPLER_BINDSLOTS; ++i) {
                        if (b.samplers[i].id != SG_INVALID_ID) {
                            auto it = self->samplers_.find(b.samplers[i].id);
                            if (it == self->samplers_.end()) return false;
                            b.samplers[i] = it->second;
                        }
                    }
                    sg_apply_bindings(&b);
                }
                return true;
            }
            case Op::SgApplyUniforms: {
                uint8_t slot = 0;
                std::span<const uint8_t> data;
                if (!readSgApplyUniforms(c, slot, data)) return false;
                if (cx->applyDraws && cx->inAnyPass && !data.empty()) {
                    sg_apply_uniforms(slot, sg_range{data.data(), data.size()});
                }
                return true;
            }
            case Op::SgDraw: {
                int32_t base = 0, ne = 0, ni = 0;
                if (!readSgDraw(c, base, ne, ni)) return false;
                if (cx->applyDraws && cx->inAnyPass) {
                    sg_draw(base, ne, ni);
                    ++cx->info->drawCalls;
                }
                return true;
            }
            case Op::SgResetStateCache:
                if (cx->applyDraws) sg_reset_state_cache();
                return true;

            default:
                SPDLOG_WARN("SokolReplay: unexpected SP2S op {}", static_cast<uint16_t>(op));
                return false;
            }
        },
        &ctx);

    if (!ok) {
        SPDLOG_ERROR("SokolReplay: SP2S decode/replay failed (seq={} ops={})",
                     outInfo.seq, outInfo.opCount);
        // A failed packet may stop before the first pass or between
        // passes. Clearing offsets alone leaves sokol's cursor advanced.
        if (ctx.inAnyPass) sg_end_pass();
        if (ctx.inAnyPass || !appendOffsetRemap_.empty() ||
            !bufUpdatedThisFrame_.empty() || !imgUpdatedThisFrame_.empty()) {
            commitFrame();
        }
    }
    return ok;
}

} // namespace spyder
