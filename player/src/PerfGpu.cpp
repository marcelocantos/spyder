// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include "PerfGpu.h"

#include "sokol_gfx.h"
#include "shaders/perf_load.h"

#include <spdlog/spdlog.h>

#include <algorithm>
#include <cstdlib>

namespace spyder::perfgpu {

namespace {

constexpr int kLoadTargetPx = 1024;

bool g_frameBegun = false;

struct Load {
    bool tried = false;
    bool ok = false;
    sg_image img{};
    sg_view view{};
    sg_shader shd{};
    sg_pipeline pip{};
};
Load g_load;

bool makeLoad() {
    if (g_load.tried) return g_load.ok;
    g_load.tried = true;
    sg_image_desc id{};
    id.usage.color_attachment = true;
    id.width = kLoadTargetPx;
    id.height = kLoadTargetPx;
    id.pixel_format = SG_PIXELFORMAT_RGBA8;
    id.sample_count = 1;
    id.label = "perf-load-target";
    g_load.img = sg_make_image(&id);
    sg_view_desc vd{};
    vd.color_attachment.image = g_load.img;
    g_load.view = sg_make_view(&vd);
    const sg_shader_desc* sd = perf_load_shader_desc(sg_query_backend());
    if (!sd) {
        SPDLOG_WARN("PerfGpu: no perf_load shader for this backend; GPU load off");
        return false;
    }
    g_load.shd = sg_make_shader(sd);
    sg_pipeline_desc pd{};
    pd.shader = g_load.shd;
    pd.colors[0].pixel_format = SG_PIXELFORMAT_RGBA8;
    pd.depth.pixel_format = SG_PIXELFORMAT_NONE;
    pd.sample_count = 1;
    pd.label = "perf-load";
    g_load.pip = sg_make_pipeline(&pd);
    g_load.ok = sg_query_image_state(g_load.img) == SG_RESOURCESTATE_VALID &&
                sg_query_view_state(g_load.view) == SG_RESOURCESTATE_VALID &&
                sg_query_pipeline_state(g_load.pip) == SG_RESOURCESTATE_VALID;
    SPDLOG_WARN("PerfGpu: artificial GPU load {} ({} iterations/pixel on {}x{})",
                g_load.ok ? "armed" : "FAILED", loadIterations(), kLoadTargetPx,
                kLoadTargetPx);
    return g_load.ok;
}

void runLoad() {
    const int iters = loadIterations();
    if (iters <= 0 || !makeLoad()) return;
    sg_pass p{};
    p.action.colors[0].load_action = SG_LOADACTION_DONTCARE;
    p.action.colors[0].store_action = SG_STOREACTION_STORE;
    p.attachments.colors[0] = g_load.view;
    sg_begin_pass(&p);
    sg_apply_pipeline(g_load.pip);
    fs_params_t params{};
    params.u_load[0] = static_cast<float>(iters);
    sg_apply_uniforms(UB_fs_params, SG_RANGE(params));
    sg_draw(0, 3, 1);
    sg_end_pass();
}

} // namespace

int loadIterations() {
    static const int n = [] {
        const char* e = std::getenv("SPYDER_PERF_GPU_LOAD");
        return (e && *e) ? std::max(0, std::atoi(e)) : 0;
    }();
    return n;
}

void passBegun() {
    if (g_frameBegun) return;
    g_frameBegun = true;
    detail::timerBegin();
}

void beforeCommit() {
    if (!g_frameBegun) return;  // nothing recorded this frame
    runLoad();
    detail::timerEnd();
}

void afterCommit() {
    detail::timerAfterCommit();
    g_frameBegun = false;
}

void poll(std::vector<double>& outMs) { detail::timerPoll(outMs); }

const char* method() { return detail::timerMethod(); }

} // namespace spyder::perfgpu
