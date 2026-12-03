// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Full sokol_gfx SP2S op serialization & deserialization (🎯T128.2.2 / 🎯T128.2.4).
//
// Wire-stable explicit encoding for ops 50..74 (SgMake* / SgDestroy* /
// SgUpdate* / SgAppendBuffer / SgBeginPass / SgApply* / SgDraw / SgEndPass /
// SgCommit / SgResetStateCache). Shared verbatim with spyder's player replay.
#pragma once

#include <player/CmdStream.h>
#include "sokol_gfx.h"

#include <cstdint>
#include <deque>
#include <span>
#include <string>
#include <vector>

namespace spyder::cmdstream {

// Owned backing storage for a decoded sg_shader_desc. `desc` holds pointers
// into `strings`, `vsBytes`, `fsBytes`, `csBytes`; keep this struct alive
// across sg_make_shader(&owned.desc).
struct OwnedShaderDesc {
    sg_shader_desc desc{};
    std::deque<std::string> strings; // deque keeps .c_str() stable across push_back
    std::vector<uint8_t> vsBytes;
    std::vector<uint8_t> fsBytes;
    std::vector<uint8_t> csBytes;

    const char* intern(std::string s) {
        if (s.empty()) return nullptr;
        strings.push_back(std::move(s));
        return strings.back().c_str();
    }
};

struct DecodedPass {
    bool isSwapchain = false;
    bool compute = false;
    sg_pass_action action{};
    sg_attachments attachments{}; // server sg_view IDs (player remaps)
};

// ── Writers ──────────────────────────────────────────────────────────────────

void writeSgMakeBuffer(Writer& w, uint32_t id, const sg_buffer_desc& d);
void writeSgDestroyBuffer(Writer& w, uint32_t id);
void writeSgUpdateBuffer(Writer& w, uint32_t id, const void* data, size_t size);
void writeSgAppendBuffer(Writer& w, uint32_t id, int32_t expectedOffset,
                         const void* data, size_t size);

void writeSgMakeImage(Writer& w, uint32_t id, const sg_image_desc& d);
void writeSgDestroyImage(Writer& w, uint32_t id);
void writeSgUpdateImage(Writer& w, uint32_t id, const sg_image_data& data);

void writeSgMakeSampler(Writer& w, uint32_t id, const sg_sampler_desc& d);
void writeSgDestroySampler(Writer& w, uint32_t id);

void writeSgMakeView(Writer& w, uint32_t id, const sg_view_desc& d);
void writeSgDestroyView(Writer& w, uint32_t id);

void writeSgMakeShader(Writer& w, uint32_t id, uint8_t wireBackend,
                       const sg_shader_desc& d);
void writeSgDestroyShader(Writer& w, uint32_t id);

void writeSgMakePipeline(Writer& w, uint32_t id, const sg_pipeline_desc& d);
void writeSgDestroyPipeline(Writer& w, uint32_t id);

void writeSgBeginPass(Writer& w, const sg_pass& pass);
void writeSgEndPass(Writer& w);
void writeSgCommit(Writer& w);

void writeSgApplyViewport(Writer& w, float x, float y, float width, float height,
                          bool originTopLeft);
void writeSgApplyScissor(Writer& w, float x, float y, float width, float height,
                         bool originTopLeft);
void writeSgApplyPipeline(Writer& w, uint32_t pipelineId);
void writeSgApplyBindings(Writer& w, const sg_bindings& b);
void writeSgApplyUniforms(Writer& w, uint8_t ubSlot, const void* data, size_t size);
void writeSgDraw(Writer& w, int32_t baseElement, int32_t numElements,
                 int32_t numInstances);
void writeSgResetStateCache(Writer& w);

// ── Readers ──────────────────────────────────────────────────────────────────
// Each reader consumes the op payload AFTER the Op tag has been read.

bool readSgMakeBuffer(Reader::Cursor& c, const Cache& cache, uint32_t& id,
                      sg_buffer_desc& outDesc, std::vector<uint8_t>& outData);
bool readSgUpdateBuffer(Reader::Cursor& c, uint32_t& id,
                        std::span<const uint8_t>& outData);
bool readSgAppendBuffer(Reader::Cursor& c, uint32_t& id, int32_t& expectedOffset,
                        std::span<const uint8_t>& outData);

bool readSgMakeImage(Reader::Cursor& c, const Cache& cache, uint32_t& id,
                     sg_image_desc& outDesc,
                     std::vector<std::vector<uint8_t>>& outMips);
bool readSgUpdateImage(Reader::Cursor& c, uint32_t& id, sg_image_data& outData);

bool readSgMakeSampler(Reader::Cursor& c, uint32_t& id, sg_sampler_desc& outDesc);
bool readSgMakeView(Reader::Cursor& c, uint32_t& id, sg_view_desc& outDesc);
bool readSgMakeShader(Reader::Cursor& c, const Cache& cache, uint32_t& id,
                      uint8_t& outWireBackend, OwnedShaderDesc& outOwned);
bool readSgMakePipeline(Reader::Cursor& c, uint32_t& id, sg_pipeline_desc& outDesc);

bool readSgBeginPass(Reader::Cursor& c, DecodedPass& outPass);
bool readSgApplyViewport(Reader::Cursor& c, float& x, float& y, float& w,
                         float& h, bool& originTopLeft);
bool readSgApplyScissor(Reader::Cursor& c, float& x, float& y, float& w,
                        float& h, bool& originTopLeft);
bool readSgApplyBindings(Reader::Cursor& c, sg_bindings& outBindings);
bool readSgApplyUniforms(Reader::Cursor& c, uint8_t& ubSlot,
                         std::span<const uint8_t>& outData);
bool readSgDraw(Reader::Cursor& c, int32_t& baseElement, int32_t& numElements,
                int32_t& numInstances);

} // namespace spyder::cmdstream
