// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// PerfGpu — GPU frame time and the artificial GPU load for stream performance
// attribution (ge 🎯T220). SokolReplay calls the three hooks around each
// replayed frame on the render thread:
//
//   passBegun()     before every sg_begin_pass (acts on the frame's first)
//   beforeCommit()  after the frame's last sg_end_pass, before sg_commit
//   afterCommit()   after sg_commit
//
// GPU time per backend:
//   Metal   the frame's own command buffer, GPUEndTime − GPUStartTime, read in
//           its completion handler (SokolSurface_apple.mm owns sokol's IMPL).
//   Vulkan  timestamp queries in sokol's frame command buffer: one at the
//           COLOR_ATTACHMENT_OUTPUT stage just before the first pass begins
//           (the stage the submit waits at for the swapchain image, so the
//           stamp lands after that wait), one at BOTTOM_OF_PIPE before the
//           submit (SokolBackendVK_android.c). Both stamps sit outside any
//           render pass: a tiler resolves a stamp written inside a pass at
//           the pass's end, which measured a whole frame as 0 ms.
//   GLES3   GL_EXT_disjoint_timer_query TIME_ELAPSED around the same span,
//           when the driver offers it (SokolBackendGLES_android.c).
//   other   none: GPU time is reported n/a and the classifier relies on the
//           CPU-side replay time, which includes sokol's wait for a free
//           in-flight frame (the CPU-visible symptom of a saturated GPU).
//
// GPU load (debug): SPYDER_PERF_GPU_LOAD=<iterations> draws one fullscreen
// triangle into a 1024² offscreen target per frame, each pixel spinning that
// many iterations of dependent trig (shaders/perf_load.glsl). 0 / unset = off.
#pragma once

#include <vector>

namespace spyder::perfgpu {

void passBegun();
void beforeCommit();
void afterCommit();

// GPU frame times (ms) that completed since the last call.
void poll(std::vector<double>& outMs);

// "metal-cb", "vk-timestamp", "gl-timer-query" or "none".
const char* method();

// Iterations per pixel of the artificial load (0 = off).
int loadIterations();

namespace detail {
// Platform timer, implemented beside each sokol backend.
void timerBegin();
void timerEnd();
void timerAfterCommit();
void timerPoll(std::vector<double>& outMs);
const char* timerMethod();
} // namespace detail

} // namespace spyder::perfgpu
