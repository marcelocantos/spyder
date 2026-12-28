// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// SokolReplay — executes full SP2S sokol_gfx command streams on the player's
// local GPU (🎯T256 / ge 🎯T128.2.1). Backend-agnostic: calls standard sg_*
// symbols (Metal on macOS/iOS, dispatched Vulkan/GLES3 on Android).
#pragma once

#include <player/CmdStream.h>
#include "sokol_gfx.h"

#include <cstdint>
#include <span>
#include <unordered_map>
#include <unordered_set>
#include <vector>

namespace spyder {

class SokolReplay {
public:
    explicit SokolReplay(cmdstream::Cache* cache);
    ~SokolReplay();

    SokolReplay(const SokolReplay&) = delete;
    SokolReplay& operator=(const SokolReplay&) = delete;

    struct FrameInfo {
        uint32_t seq = 0;
        uint16_t contentW = 0;
        uint16_t contentH = 0;
        bool hadSwapchainPass = false;
        bool committed = false;
        size_t drawCalls = 0;
        size_t opCount = 0;
    };

    // Replay one SP2S payload onto `swapchain`.
    // When `applyDraws` is false (catching up older queued frames), only
    // resource mutations (Blob, SgMake*, SgDestroy*, SgUpdate*) are applied
    // and passes/draws/commits are skipped cleanly.
    bool replay(std::span<const uint8_t> sp2sPayload,
                const sg_swapchain& swapchain,
                bool applyDraws,
                FrameInfo& outInfo);

    // Destroy all remapped GPU resources (session end / teardown).
    void reset();

private:
    cmdstream::Cache* cache_ = nullptr;
    std::unordered_map<uint32_t, sg_buffer> buffers_;
    std::unordered_map<uint32_t, sg_image> images_;
    std::unordered_map<uint32_t, sg_sampler> samplers_;
    std::unordered_map<uint32_t, sg_view> views_;
    std::unordered_map<uint32_t, sg_shader> shaders_;
    std::unordered_map<uint32_t, sg_pipeline> pipelines_;
    // Key by local buffer generation and wire offset, so a remake starts clean.
    std::unordered_map<uint64_t, int32_t> appendOffsetRemap_;
    // Coalesced buffer/image updates across multi-packet pump batches so
    // sg_update_buffer / sg_update_image is never called twice per sokol frame.
    std::unordered_map<uint32_t, std::vector<uint8_t>> pendingBufUpdates_;
    // Buffers already given an sg_update_buffer since the last sg_commit. A
    // second update in the same sokol frame (a packet dropped or cut short
    // before its commit, then a resync) stays pending until the next frame
    // rather than failing VALIDATE_UPDATEBUF_ONCE.
    std::unordered_set<uint32_t> bufUpdatedThisFrame_;
    std::unordered_map<uint32_t, std::vector<std::vector<uint8_t>>> pendingImgUpdates_;
    std::unordered_set<uint32_t> imgUpdatedThisFrame_;
    bool warnedUnknownUpload_ = false;
    bool updateImage(uint32_t id, const sg_image_data& data);
    bool flushPendingUpdates();
    void commitFrame();
    // Apply a queued update for one buffer now (before it is bound), so the
    // frame that updates and then draws with a buffer sees its new contents.
    void flushPendingBuffer(uint32_t srvId);
};

} // namespace spyder
