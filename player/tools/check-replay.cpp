// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#define DOCTEST_CONFIG_IMPLEMENT_WITH_MAIN
#include <doctest.h>
#include <player/CmdStreamSg.h>
#include <player/SokolReplay.h>

#define SOKOL_DUMMY_BACKEND
#define SOKOL_TRACE_HOOKS
#define SOKOL_VALIDATE_NON_FATAL
#define SOKOL_IMPL
#include "sokol_gfx.h"

namespace spyder::perfgpu {
void passBegun() {}
void beforeCommit() {}
void afterCommit() {}
}

namespace {
using namespace spyder;
using namespace spyder::cmdstream;

// Observe what reached sokol, including the actual object behind each view.
struct Backend {
    sg_swapchain sc{};
    sg_bindings bound{};
    std::unordered_map<uint32_t, uint32_t> pixels;
    std::vector<int> offsets;
    std::vector<uint32_t> samples;
    Backend() {
        sg_desc desc{};
        desc.environment.defaults.color_format = SG_PIXELFORMAT_RGBA8;
        desc.environment.defaults.depth_format = SG_PIXELFORMAT_NONE;
        desc.environment.defaults.sample_count = 1;
        desc.logger.func = [](const char*, uint32_t level, uint32_t, const char* msg,
                              uint32_t, const char*, void*) {
            if (level <= 1) FAIL_CHECK(std::string(msg ? msg : "sokol validation failed"));
        };
        sg_setup(desc);
        sc.width = sc.height = sc.sample_count = 1;
        sc.color_format = SG_PIXELFORMAT_RGBA8;
        sc.depth_format = SG_PIXELFORMAT_NONE;
        sg_trace_hooks hooks{};
        hooks.user_data = this;
        hooks.update_image = [](sg_image img, const sg_image_data* data, void* u) {
            auto& pixels = static_cast<Backend*>(u)->pixels;
            CHECK_FALSE(pixels.contains(img.id));
            std::memcpy(&pixels[img.id], data->mip_levels[0].ptr, sizeof(uint32_t));
        };
        hooks.apply_bindings = [](const sg_bindings* b, void* u) {
            static_cast<Backend*>(u)->bound = *b;
        };
        hooks.draw = [](int, int, int, void* u) {
            auto& b = *static_cast<Backend*>(u);
            b.offsets.push_back(b.bound.vertex_buffer_offsets[0]);
            if (b.bound.views[0].id)
                b.samples.push_back(b.pixels.at(sg_query_view_image(b.bound.views[0]).id));
        };
        sg_install_trace_hooks(&hooks);
    }
    ~Backend() { sg_shutdown(); }
};

void pipeline(Writer& w, bool texture) {
    sg_shader_desc shader{};
    shader.vertex_func.source = shader.fragment_func.source = "dummy";
    shader.attrs[0].base_type = SG_SHADERATTRBASETYPE_FLOAT;
    if (texture) {
        shader.views[0].texture.stage = SG_SHADERSTAGE_FRAGMENT;
        shader.views[0].texture.image_type = SG_IMAGETYPE_2D;
        shader.views[0].texture.sample_type = SG_IMAGESAMPLETYPE_FLOAT;
        shader.samplers[0].stage = SG_SHADERSTAGE_FRAGMENT;
        shader.texture_sampler_pairs[0].stage = SG_SHADERSTAGE_FRAGMENT;
        writeSgMakeSampler(w, 1, {});
    }
    writeSgMakeShader(w, 1, 0, shader);
    sg_pipeline_desc pip{};
    pip.shader.id = 1;
    pip.layout.attrs[0].format = SG_VERTEXFORMAT_FLOAT;
    writeSgMakePipeline(w, 1, pip);
}

void draw(Writer& w, const sg_bindings& bindings) {
    writeSgBeginPass(w, {});
    writeSgApplyPipeline(w, 1);
    writeSgApplyBindings(w, bindings);
    writeSgDraw(w, 0, 3, 1);
    writeSgEndPass(w);
}

TEST_CASE("append after a failed packet starts with a fresh cursor and remap") {
    Backend gpu;
    Cache cache;
    SokolReplay replay(&cache);
    SokolReplay::FrameInfo info;
    const float verts[3] = {1, 2, 3};
    Writer bad;
    bad.frameBegin(1, true);
    pipeline(bad, false);
    sg_buffer_desc d{};
    d.usage.stream_update = d.usage.vertex_buffer = true;
    d.size = sizeof(verts);
    writeSgMakeBuffer(bad, 1, d);
    writeSgAppendBuffer(bad, 1, 0, verts, sizeof(float));
    bad.putOp(Op::SgUpdateBuffer); // truncated
    REQUIRE_FALSE(replay.replay(bad.bytes(), gpu.sc, true, info));

    Writer good;
    good.frameBegin(2, false);
    int offset = 0;
    SUBCASE("an exact fit") {}
    SUBCASE("a remapped range with a headerless continuation") {
        offset = sizeof(float);
        d.size += offset;
        writeSgDestroyBuffer(good, 1);
        writeSgMakeBuffer(good, 1, d);
    }
    // Synthetic decoder case. The recorder starts each packet with FrameBegin,
    // which clears remaps. This headerless tail continues the same wire frame.
    writeSgAppendBuffer(good, 1, offset, verts, sizeof(verts));
    REQUIRE(replay.replay(good.bytes(), gpu.sc, true, info));
    Writer tail;
    sg_bindings b{};
    b.vertex_buffers[0].id = 1;
    b.vertex_buffer_offsets[0] = offset;
    draw(tail, b);
    writeSgCommit(tail);
    tail.frameEnd();
    REQUIRE(replay.replay(tail.bytes(), gpu.sc, true, info));
    REQUIRE(gpu.offsets.size() == 1);
    CHECK(gpu.offsets.front() == 0);
}

TEST_CASE("restore and update preserve each draw's texture") {
    Backend gpu;
    Cache cache;
    SokolReplay replay(&cache);
    SokolReplay::FrameInfo info;
    Writer w;
    w.frameBegin(1, true);
    pipeline(w, true);
    const float verts[3] = {1, 2, 3};
    sg_buffer_desc bd{};
    bd.usage.vertex_buffer = bd.usage.immutable = true;
    bd.size = sizeof(verts);
    bd.data = {verts, sizeof(verts)};
    writeSgMakeBuffer(w, 1, bd);
    sg_image_desc d{};
    d.usage.stream_update = true;
    d.width = d.height = 1;
    d.pixel_format = SG_PIXELFORMAT_RGBA8;
    writeSgMakeImage(w, 1, d);
    sg_view_desc view{};
    view.texture.image.id = 1;
    writeSgMakeView(w, 1, view);
    sg_bindings b{};
    b.vertex_buffers[0].id = b.views[0].id = b.samplers[0].id = 1;
    bool recreate = false;
    SUBCASE("old recordings with repeated updates") {}
    SUBCASE("new recordings with replacement views") { recreate = true; }
    for (uint32_t pixel : {11u, 22u}) {
        if (pixel == 22 && recreate) {
            writeSgDestroyView(w, 1);
            writeSgDestroyImage(w, 1);
            writeSgMakeImage(w, 1, d);
            writeSgMakeView(w, 1, view);
        }
        sg_image_data data{};
        data.mip_levels[0] = {&pixel, sizeof(pixel)};
        writeSgUpdateImage(w, 1, data);
        draw(w, b);
    }
    writeSgCommit(w);
    w.frameEnd();
    REQUIRE(replay.replay(w.bytes(), gpu.sc, true, info));
    CHECK((gpu.samples == std::vector<uint32_t>{11, 22}));
}

TEST_CASE("legacy uploads without a make do not block later draws") {
    Backend gpu;
    Cache cache;
    SokolReplay replay(&cache);
    SokolReplay::FrameInfo info;
    const float verts[3] = {1, 2, 3};
    sg_bindings bindings{};
    bindings.vertex_buffers[0].id = 1;
    for (uint32_t seq = 1; seq <= 3; ++seq) {
        Writer w;
        w.frameBegin(seq, seq == 1);
        if (seq == 1) {
            pipeline(w, false);
            sg_buffer_desc bd{};
            bd.usage.vertex_buffer = bd.usage.immutable = true;
            bd.size = sizeof(verts);
            bd.data = {verts, sizeof(verts)};
            writeSgMakeBuffer(w, 1, bd);
            sg_image_data data{};
            data.mip_levels[0] = {&seq, sizeof(seq)};
            writeSgUpdateImage(w, 99, data);
            writeSgUpdateBuffer(w, 99, verts, sizeof(verts));
        }
        draw(w, bindings);
        writeSgCommit(w);
        w.frameEnd();
        CHECK(replay.replay(w.bytes(), gpu.sc, true, info));
        CHECK(gpu.offsets.size() == seq);
    }
}
} // namespace
