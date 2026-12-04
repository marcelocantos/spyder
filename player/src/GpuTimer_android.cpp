// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T220 Android GPU timer: forwards to whichever sokol backend .so is bound
// (Vulkan timestamps or GL timer queries; see GpuTimerVK_android.inc and
// GpuTimerGLES_android.inc). Both .so are linked into libmain; only the bound
// one is called.

#include "PerfGpu.h"

#include "sokol_gfx.h"

extern "C" {
void spyder_vk_gpu_timer_begin(void);
void spyder_vk_gpu_timer_end(void);
void spyder_vk_gpu_timer_abandon(void);
int spyder_vk_gpu_timer_poll(double* outMs, int max);
void spyder_gles_gpu_timer_begin(void);
void spyder_gles_gpu_timer_end(void);
void spyder_gles_gpu_timer_abandon(void);
int spyder_gles_gpu_timer_poll(double* outMs, int max);
}

namespace spyder::perfgpu::detail {

namespace {
bool isVk() { return sg_isvalid() && sg_query_backend() == SG_BACKEND_VULKAN; }
bool isGl() { return sg_isvalid() && sg_query_backend() == SG_BACKEND_GLES3; }
} // namespace

void timerBegin() {
    if (isVk()) spyder_vk_gpu_timer_begin();
    else if (isGl()) spyder_gles_gpu_timer_begin();
}

void timerEnd() {
    if (isVk()) spyder_vk_gpu_timer_end();
    else if (isGl()) spyder_gles_gpu_timer_end();
}

void timerAfterCommit() {
    // A frame whose replay failed commits without reaching timerEnd.
    if (isVk()) spyder_vk_gpu_timer_abandon();
    else if (isGl()) spyder_gles_gpu_timer_abandon();
}

void timerPoll(std::vector<double>& outMs) {
    double buf[16];
    int n = 0;
    if (isVk()) n = spyder_vk_gpu_timer_poll(buf, 16);
    else if (isGl()) n = spyder_gles_gpu_timer_poll(buf, 16);
    outMs.insert(outMs.end(), buf, buf + n);
}

const char* timerMethod() {
    if (isVk()) return "vk-timestamp";
    if (isGl()) return "gl-timer-query";
    return "none";
}

} // namespace spyder::perfgpu::detail
