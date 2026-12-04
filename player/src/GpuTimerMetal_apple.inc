// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T220 GPU frame time on Metal. Included at the end of SokolSurface_apple.mm,
// the translation unit that owns sokol's IMPL, so it can reach the frame's own
// command buffer (_sg.mtl.cmd_buffer) before sg_commit commits it. Its
// completion handler reads GPUEndTime − GPUStartTime on Metal's thread; the
// render thread drains the results in timerPoll.

#include "PerfGpu.h"

#include <algorithm>
#include <mutex>

namespace spyder::perfgpu::detail {

namespace {
// Never destroyed: a command buffer can complete on Metal's thread while the
// process exits, after static destructors would have run.
struct GpuDone {
    std::mutex mu;
    std::vector<double> ms;
    double prevEnd = 0;  // GPUEndTime of the last completed buffer (s)
};
GpuDone& gpuDone() {
    static GpuDone* g = new GpuDone;
    return *g;
}
} // namespace

void timerBegin() {}

void timerEnd() {
    id<MTLCommandBuffer> cb = _sg.mtl.cmd_buffer;
    if (cb == nil) return;
    [cb addCompletedHandler:^(id<MTLCommandBuffer> done) {
        if (done.status != MTLCommandBufferStatusCompleted) return;
        // Successive frames' command buffers overlap on the GPU when more
        // than one is in flight, so each buffer's own span double-counts the
        // overlap. Count only the time past the previous buffer's end: the
        // GPU time this frame added.
        GpuDone& d = gpuDone();
        std::lock_guard<std::mutex> lk(d.mu);
        const double start = std::max(done.GPUStartTime, d.prevEnd);
        const double end = done.GPUEndTime;
        if (end <= 0.0 || end < start) return;
        d.prevEnd = end;
        if (d.ms.size() < 1024) d.ms.push_back((end - start) * 1000.0);
    }];
}

void timerAfterCommit() {}

void timerPoll(std::vector<double>& outMs) {
    GpuDone& d = gpuDone();
    std::lock_guard<std::mutex> lk(d.mu);
    outMs.insert(outMs.end(), d.ms.begin(), d.ms.end());
    d.ms.clear();
}

const char* timerMethod() { return "metal-cb"; }

} // namespace spyder::perfgpu::detail
