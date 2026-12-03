// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include <player/CmdStreamSg.h>

#include <algorithm>
#include <cstring>

namespace spyder::cmdstream {

namespace {

uint8_t packBufferUsage(const sg_buffer_usage& u) {
    uint8_t f = 0;
    if (u.vertex_buffer)  f |= 1u << 0;
    if (u.index_buffer)   f |= 1u << 1;
    if (u.storage_buffer) f |= 1u << 2;
    if (u.immutable)      f |= 1u << 3;
    if (u.dynamic_update) f |= 1u << 4;
    if (u.stream_update)  f |= 1u << 5;
    return f;
}

sg_buffer_usage unpackBufferUsage(uint8_t f) {
    sg_buffer_usage u{};
    u.vertex_buffer  = (f & (1u << 0)) != 0;
    u.index_buffer   = (f & (1u << 1)) != 0;
    u.storage_buffer = (f & (1u << 2)) != 0;
    u.immutable      = (f & (1u << 3)) != 0;
    u.dynamic_update = (f & (1u << 4)) != 0;
    u.stream_update  = (f & (1u << 5)) != 0;
    return u;
}

uint8_t packImageUsage(const sg_image_usage& u) {
    uint8_t f = 0;
    if (u.storage_image)            f |= 1u << 0;
    if (u.color_attachment)         f |= 1u << 1;
    if (u.resolve_attachment)       f |= 1u << 2;
    if (u.depth_stencil_attachment) f |= 1u << 3;
    if (u.immutable)                f |= 1u << 4;
    if (u.dynamic_update)           f |= 1u << 5;
    if (u.stream_update)            f |= 1u << 6;
    return f;
}

sg_image_usage unpackImageUsage(uint8_t f) {
    sg_image_usage u{};
    u.storage_image            = (f & (1u << 0)) != 0;
    u.color_attachment         = (f & (1u << 1)) != 0;
    u.resolve_attachment       = (f & (1u << 2)) != 0;
    u.depth_stencil_attachment = (f & (1u << 3)) != 0;
    u.immutable                = (f & (1u << 4)) != 0;
    u.dynamic_update           = (f & (1u << 5)) != 0;
    u.stream_update            = (f & (1u << 6)) != 0;
    return u;
}

void writeShaderFunc(Writer& w, const sg_shader_function& fn, Hash& outBlob,
                     uint8_t& outKind) {
    // kind: 0 = absent, 1 = source (utf8), 2 = bytecode
    if (fn.bytecode.ptr && fn.bytecode.size > 0) {
        outKind = 2;
        outBlob = w.emitBlob(fn.bytecode.ptr, fn.bytecode.size);
    } else if (fn.source && fn.source[0] != '\0') {
        outKind = 1;
        outBlob = w.emitBlob(fn.source, std::strlen(fn.source));
    } else {
        outKind = 0;
        outBlob = {};
    }
}

void writeShaderFuncRef(Writer& w, uint8_t kind, const Hash& blob,
                        const sg_shader_function& fn) {
    w.putU8(kind);
    if (kind != 0) {
        w.putHash(blob);
        w.putStr(fn.entry);
        w.putStr(fn.d3d11_target);
    }
}

bool readShaderFuncRef(Reader::Cursor& c, const Cache& cache,
                       OwnedShaderDesc& owned, sg_shader_function& fn,
                       std::vector<uint8_t>& storage) {
    const uint8_t kind = c.u8();
    if (!c.ok) return false;
    if (kind == 0) return true;
    const Hash h = c.hash();
    std::string entry = c.str();
    std::string target = c.str();
    if (!c.ok) return false;
    const auto* blob = cache.get(h);
    if (!blob) return false;
    storage = *blob;
    if (kind == 1) {
        storage.push_back(0); // null-terminate shader source
        fn.source = reinterpret_cast<const char*>(storage.data());
    } else if (kind == 2) {
        fn.bytecode.ptr = storage.data();
        fn.bytecode.size = storage.size();
    } else {
        return false;
    }
    fn.entry = owned.intern(std::move(entry));
    fn.d3d11_target = owned.intern(std::move(target));
    return true;
}

void writeStencilFace(Writer& w, const sg_stencil_face_state& f) {
    w.putU8(static_cast<uint8_t>(f.compare));
    w.putU8(static_cast<uint8_t>(f.fail_op));
    w.putU8(static_cast<uint8_t>(f.depth_fail_op));
    w.putU8(static_cast<uint8_t>(f.pass_op));
}

void readStencilFace(Reader::Cursor& c, sg_stencil_face_state& f) {
    f.compare = static_cast<sg_compare_func>(c.u8());
    f.fail_op = static_cast<sg_stencil_op>(c.u8());
    f.depth_fail_op = static_cast<sg_stencil_op>(c.u8());
    f.pass_op = static_cast<sg_stencil_op>(c.u8());
}

} // namespace

// ── Buffer ops ───────────────────────────────────────────────────────────────

void writeSgMakeBuffer(Writer& w, uint32_t id, const sg_buffer_desc& d) {
    const bool hasData = d.data.ptr && d.data.size > 0;
    Hash dataHash{};
    if (hasData) {
        dataHash = w.emitBlob(d.data.ptr, d.data.size);
    }
    w.putOp(Op::SgMakeBuffer);
    w.putU32(id);
    const size_t sz = d.size > 0 ? d.size : d.data.size;
    w.putU32(static_cast<uint32_t>(sz));
    w.putU8(packBufferUsage(d.usage));
    w.putU8(hasData ? 1 : 0);
    if (hasData) w.putHash(dataHash);
}

void writeSgDestroyBuffer(Writer& w, uint32_t id) {
    w.putOp(Op::SgDestroyBuffer);
    w.putU32(id);
}

void writeSgUpdateBuffer(Writer& w, uint32_t id, const void* data, size_t size) {
    w.putOp(Op::SgUpdateBuffer);
    w.putU32(id);
    w.putU32(static_cast<uint32_t>(size));
    w.putBytes(data, size);
}

void writeSgAppendBuffer(Writer& w, uint32_t id, int32_t expectedOffset,
                         const void* data, size_t size) {
    w.putOp(Op::SgAppendBuffer);
    w.putU32(id);
    w.putI32(expectedOffset);
    w.putU32(static_cast<uint32_t>(size));
    w.putBytes(data, size);
}

bool readSgMakeBuffer(Reader::Cursor& c, const Cache& cache, uint32_t& id,
                      sg_buffer_desc& outDesc, std::vector<uint8_t>& outData) {
    outDesc = {};
    outData.clear();
    id = c.u32();
    outDesc.size = c.u32();
    outDesc.usage = unpackBufferUsage(c.u8());
    const uint8_t hasData = c.u8();
    if (!c.ok) return false;
    if (hasData) {
        const Hash h = c.hash();
        if (!c.ok) return false;
        const auto* blob = cache.get(h);
        if (!blob) return false;
        outData = *blob;
        outDesc.data.ptr = outData.data();
        outDesc.data.size = outData.size();
        if (outDesc.size == 0) outDesc.size = outData.size();
    }
    return true;
}

bool readSgUpdateBuffer(Reader::Cursor& c, uint32_t& id,
                        std::span<const uint8_t>& outData) {
    id = c.u32();
    const uint32_t sz = c.u32();
    outData = c.bytes(sz);
    return c.ok;
}

bool readSgAppendBuffer(Reader::Cursor& c, uint32_t& id, int32_t& expectedOffset,
                        std::span<const uint8_t>& outData) {
    id = c.u32();
    expectedOffset = c.i32();
    const uint32_t sz = c.u32();
    outData = c.bytes(sz);
    return c.ok;
}

// ── Image ops ────────────────────────────────────────────────────────────────

void writeSgMakeImage(Writer& w, uint32_t id, const sg_image_desc& d) {
    // Emit content-addressed blobs for every populated mip level BEFORE the op.
    uint8_t nDataMips = 0;
    Hash mipHashes[SG_MAX_MIPMAPS]{};
    for (int i = 0; i < SG_MAX_MIPMAPS; ++i) {
        if (d.data.mip_levels[i].ptr && d.data.mip_levels[i].size > 0) {
            mipHashes[i] = w.emitBlob(d.data.mip_levels[i].ptr,
                                      d.data.mip_levels[i].size);
            nDataMips = static_cast<uint8_t>(i + 1);
        }
    }
    w.putOp(Op::SgMakeImage);
    w.putU32(id);
    w.putU8(static_cast<uint8_t>(d.type));
    w.putU8(packImageUsage(d.usage));
    w.putU16(static_cast<uint16_t>(d.width));
    w.putU16(static_cast<uint16_t>(d.height));
    w.putU16(static_cast<uint16_t>(d.num_slices));
    w.putU8(static_cast<uint8_t>(d.num_mipmaps));
    w.putU16(static_cast<uint16_t>(d.pixel_format));
    w.putU8(static_cast<uint8_t>(d.sample_count));
    w.putU8(nDataMips);
    for (uint8_t i = 0; i < nDataMips; ++i) {
        const bool present = d.data.mip_levels[i].ptr && d.data.mip_levels[i].size > 0;
        w.putU8(present ? 1 : 0);
        if (present) w.putHash(mipHashes[i]);
    }
}

void writeSgDestroyImage(Writer& w, uint32_t id) {
    w.putOp(Op::SgDestroyImage);
    w.putU32(id);
}

void writeSgUpdateImage(Writer& w, uint32_t id, const sg_image_data& data) {
    uint8_t nDataMips = 0;
    for (int i = 0; i < SG_MAX_MIPMAPS; ++i) {
        if (data.mip_levels[i].ptr && data.mip_levels[i].size > 0) {
            nDataMips = static_cast<uint8_t>(i + 1);
        }
    }
    w.putOp(Op::SgUpdateImage);
    w.putU32(id);
    w.putU8(nDataMips);
    for (uint8_t i = 0; i < nDataMips; ++i) {
        const size_t sz = data.mip_levels[i].ptr ? data.mip_levels[i].size : 0;
        w.putU32(static_cast<uint32_t>(sz));
        w.putBytes(data.mip_levels[i].ptr, sz);
    }
}

bool readSgMakeImage(Reader::Cursor& c, const Cache& cache, uint32_t& id,
                     sg_image_desc& outDesc,
                     std::vector<std::vector<uint8_t>>& outMips) {
    outDesc = {};
    outMips.clear();
    id = c.u32();
    outDesc.type = static_cast<sg_image_type>(c.u8());
    outDesc.usage = unpackImageUsage(c.u8());
    outDesc.width = c.u16();
    outDesc.height = c.u16();
    outDesc.num_slices = c.u16();
    outDesc.num_mipmaps = c.u8();
    outDesc.pixel_format = static_cast<sg_pixel_format>(c.u16());
    outDesc.sample_count = c.u8();
    const uint8_t nDataMips = c.u8();
    if (!c.ok || nDataMips > SG_MAX_MIPMAPS) return false;
    outMips.resize(nDataMips);
    for (uint8_t i = 0; i < nDataMips; ++i) {
        const uint8_t present = c.u8();
        if (!c.ok) return false;
        if (present) {
            const Hash h = c.hash();
            if (!c.ok) return false;
            const auto* blob = cache.get(h);
            if (!blob) return false;
            outMips[i] = *blob;
            outDesc.data.mip_levels[i].ptr = outMips[i].data();
            outDesc.data.mip_levels[i].size = outMips[i].size();
        }
    }
    return true;
}

bool readSgUpdateImage(Reader::Cursor& c, uint32_t& id, sg_image_data& outData) {
    outData = {};
    id = c.u32();
    const uint8_t nDataMips = c.u8();
    if (!c.ok || nDataMips > SG_MAX_MIPMAPS) return false;
    for (uint8_t i = 0; i < nDataMips; ++i) {
        const uint32_t sz = c.u32();
        auto s = c.bytes(sz);
        if (!c.ok) return false;
        if (sz > 0) {
            outData.mip_levels[i].ptr = s.data();
            outData.mip_levels[i].size = s.size();
        }
    }
    return true;
}

// ── Sampler ops ──────────────────────────────────────────────────────────────

void writeSgMakeSampler(Writer& w, uint32_t id, const sg_sampler_desc& d) {
    w.putOp(Op::SgMakeSampler);
    w.putU32(id);
    w.putU8(static_cast<uint8_t>(d.min_filter));
    w.putU8(static_cast<uint8_t>(d.mag_filter));
    w.putU8(static_cast<uint8_t>(d.mipmap_filter));
    w.putU8(static_cast<uint8_t>(d.wrap_u));
    w.putU8(static_cast<uint8_t>(d.wrap_v));
    w.putU8(static_cast<uint8_t>(d.wrap_w));
    w.putF32(d.min_lod);
    w.putF32(d.max_lod);
    w.putU8(static_cast<uint8_t>(d.border_color));
    w.putU8(static_cast<uint8_t>(d.compare));
    w.putU32(d.max_anisotropy);
}

void writeSgDestroySampler(Writer& w, uint32_t id) {
    w.putOp(Op::SgDestroySampler);
    w.putU32(id);
}

bool readSgMakeSampler(Reader::Cursor& c, uint32_t& id, sg_sampler_desc& outDesc) {
    outDesc = {};
    id = c.u32();
    outDesc.min_filter = static_cast<sg_filter>(c.u8());
    outDesc.mag_filter = static_cast<sg_filter>(c.u8());
    outDesc.mipmap_filter = static_cast<sg_filter>(c.u8());
    outDesc.wrap_u = static_cast<sg_wrap>(c.u8());
    outDesc.wrap_v = static_cast<sg_wrap>(c.u8());
    outDesc.wrap_w = static_cast<sg_wrap>(c.u8());
    outDesc.min_lod = c.f32();
    outDesc.max_lod = c.f32();
    outDesc.border_color = static_cast<sg_border_color>(c.u8());
    outDesc.compare = static_cast<sg_compare_func>(c.u8());
    outDesc.max_anisotropy = c.u32();
    return c.ok;
}

// ── View ops ─────────────────────────────────────────────────────────────────

void writeSgMakeView(Writer& w, uint32_t id, const sg_view_desc& d) {
    w.putOp(Op::SgMakeView);
    w.putU32(id);
    if (d.texture.image.id != SG_INVALID_ID) {
        w.putU8(1);
        w.putU32(d.texture.image.id);
        w.putU16(static_cast<uint16_t>(d.texture.mip_levels.base));
        w.putU16(static_cast<uint16_t>(d.texture.mip_levels.count));
        w.putU16(static_cast<uint16_t>(d.texture.slices.base));
        w.putU16(static_cast<uint16_t>(d.texture.slices.count));
    } else if (d.storage_buffer.buffer.id != SG_INVALID_ID) {
        w.putU8(2);
        w.putU32(d.storage_buffer.buffer.id);
        w.putI32(d.storage_buffer.offset);
    } else if (d.storage_image.image.id != SG_INVALID_ID) {
        w.putU8(3);
        w.putU32(d.storage_image.image.id);
        w.putU16(static_cast<uint16_t>(d.storage_image.mip_level));
        w.putU16(static_cast<uint16_t>(d.storage_image.slice));
    } else if (d.color_attachment.image.id != SG_INVALID_ID) {
        w.putU8(4);
        w.putU32(d.color_attachment.image.id);
        w.putU16(static_cast<uint16_t>(d.color_attachment.mip_level));
        w.putU16(static_cast<uint16_t>(d.color_attachment.slice));
    } else if (d.resolve_attachment.image.id != SG_INVALID_ID) {
        w.putU8(5);
        w.putU32(d.resolve_attachment.image.id);
        w.putU16(static_cast<uint16_t>(d.resolve_attachment.mip_level));
        w.putU16(static_cast<uint16_t>(d.resolve_attachment.slice));
    } else if (d.depth_stencil_attachment.image.id != SG_INVALID_ID) {
        w.putU8(6);
        w.putU32(d.depth_stencil_attachment.image.id);
        w.putU16(static_cast<uint16_t>(d.depth_stencil_attachment.mip_level));
        w.putU16(static_cast<uint16_t>(d.depth_stencil_attachment.slice));
    } else {
        w.putU8(0);
    }
}

void writeSgDestroyView(Writer& w, uint32_t id) {
    w.putOp(Op::SgDestroyView);
    w.putU32(id);
}

bool readSgMakeView(Reader::Cursor& c, uint32_t& id, sg_view_desc& outDesc) {
    outDesc = {};
    id = c.u32();
    const uint8_t kind = c.u8();
    if (!c.ok) return false;
    switch (kind) {
    case 1:
        outDesc.texture.image.id = c.u32();
        outDesc.texture.mip_levels.base = c.u16();
        outDesc.texture.mip_levels.count = c.u16();
        outDesc.texture.slices.base = c.u16();
        outDesc.texture.slices.count = c.u16();
        break;
    case 2:
        outDesc.storage_buffer.buffer.id = c.u32();
        outDesc.storage_buffer.offset = c.i32();
        break;
    case 3:
        outDesc.storage_image.image.id = c.u32();
        outDesc.storage_image.mip_level = c.u16();
        outDesc.storage_image.slice = c.u16();
        break;
    case 4:
        outDesc.color_attachment.image.id = c.u32();
        outDesc.color_attachment.mip_level = c.u16();
        outDesc.color_attachment.slice = c.u16();
        break;
    case 5:
        outDesc.resolve_attachment.image.id = c.u32();
        outDesc.resolve_attachment.mip_level = c.u16();
        outDesc.resolve_attachment.slice = c.u16();
        break;
    case 6:
        outDesc.depth_stencil_attachment.image.id = c.u32();
        outDesc.depth_stencil_attachment.mip_level = c.u16();
        outDesc.depth_stencil_attachment.slice = c.u16();
        break;
    case 0:
        break;
    default:
        return false;
    }
    return c.ok;
}

// ── Shader ops ───────────────────────────────────────────────────────────────

void writeSgMakeShader(Writer& w, uint32_t id, uint8_t wireBackend,
                       const sg_shader_desc& d) {
    Hash vsH{}, fsH{}, csH{};
    uint8_t vsK = 0, fsK = 0, csK = 0;
    writeShaderFunc(w, d.vertex_func, vsH, vsK);
    writeShaderFunc(w, d.fragment_func, fsH, fsK);
    writeShaderFunc(w, d.compute_func, csH, csK);

    w.putOp(Op::SgMakeShader);
    w.putU32(id);
    w.putU8(wireBackend);
    writeShaderFuncRef(w, vsK, vsH, d.vertex_func);
    writeShaderFuncRef(w, fsK, fsH, d.fragment_func);
    writeShaderFuncRef(w, csK, csH, d.compute_func);

    // Vertex attributes (sparse by index)
    uint8_t nAttrs = 0;
    for (int i = 0; i < SG_MAX_VERTEX_ATTRIBUTES; ++i) {
        const auto& a = d.attrs[i];
        if (a.base_type != SG_SHADERATTRBASETYPE_UNDEFINED ||
            (a.glsl_name && *a.glsl_name) || (a.hlsl_sem_name && *a.hlsl_sem_name)) {
            ++nAttrs;
        }
    }
    w.putU8(nAttrs);
    for (int i = 0; i < SG_MAX_VERTEX_ATTRIBUTES; ++i) {
        const auto& a = d.attrs[i];
        if (a.base_type != SG_SHADERATTRBASETYPE_UNDEFINED ||
            (a.glsl_name && *a.glsl_name) || (a.hlsl_sem_name && *a.hlsl_sem_name)) {
            w.putU8(static_cast<uint8_t>(i));
            w.putU8(static_cast<uint8_t>(a.base_type));
            w.putStr(a.glsl_name);
            w.putStr(a.hlsl_sem_name);
            w.putU8(a.hlsl_sem_index);
        }
    }

    // Uniform blocks
    uint8_t nUbs = 0;
    for (int i = 0; i < SG_MAX_UNIFORMBLOCK_BINDSLOTS; ++i) {
        if (d.uniform_blocks[i].stage != SG_SHADERSTAGE_NONE) ++nUbs;
    }
    w.putU8(nUbs);
    for (int i = 0; i < SG_MAX_UNIFORMBLOCK_BINDSLOTS; ++i) {
        const auto& ub = d.uniform_blocks[i];
        if (ub.stage == SG_SHADERSTAGE_NONE) continue;
        w.putU8(static_cast<uint8_t>(i));
        w.putU8(static_cast<uint8_t>(ub.stage));
        w.putU32(ub.size);
        w.putU8(ub.hlsl_register_b_n);
        w.putU8(ub.msl_buffer_n);
        w.putU8(ub.wgsl_group0_binding_n);
        w.putU8(ub.spirv_set0_binding_n);
        w.putU8(static_cast<uint8_t>(ub.layout));
        uint8_t nGlslU = 0;
        for (int j = 0; j < SG_MAX_UNIFORMBLOCK_MEMBERS; ++j) {
            if (ub.glsl_uniforms[j].type != SG_UNIFORMTYPE_INVALID) ++nGlslU;
        }
        w.putU8(nGlslU);
        for (int j = 0; j < SG_MAX_UNIFORMBLOCK_MEMBERS; ++j) {
            const auto& gu = ub.glsl_uniforms[j];
            if (gu.type == SG_UNIFORMTYPE_INVALID) continue;
            w.putU8(static_cast<uint8_t>(j));
            w.putU8(static_cast<uint8_t>(gu.type));
            w.putU16(gu.array_count);
            w.putStr(gu.glsl_name);
        }
    }

    // Views (texture / storage_buffer / storage_image)
    uint8_t nViews = 0;
    for (int i = 0; i < SG_MAX_VIEW_BINDSLOTS; ++i) {
        const auto& v = d.views[i];
        if (v.texture.stage != SG_SHADERSTAGE_NONE ||
            v.storage_buffer.stage != SG_SHADERSTAGE_NONE ||
            v.storage_image.stage != SG_SHADERSTAGE_NONE) {
            ++nViews;
        }
    }
    w.putU8(nViews);
    for (int i = 0; i < SG_MAX_VIEW_BINDSLOTS; ++i) {
        const auto& v = d.views[i];
        if (v.texture.stage != SG_SHADERSTAGE_NONE) {
            w.putU8(static_cast<uint8_t>(i));
            w.putU8(1); // texture view
            w.putU8(static_cast<uint8_t>(v.texture.stage));
            w.putU8(static_cast<uint8_t>(v.texture.image_type));
            w.putU8(static_cast<uint8_t>(v.texture.sample_type));
            w.putU8(v.texture.multisampled ? 1 : 0);
            w.putU8(v.texture.hlsl_register_t_n);
            w.putU8(v.texture.msl_texture_n);
            w.putU8(v.texture.wgsl_group1_binding_n);
            w.putU8(v.texture.spirv_set1_binding_n);
        } else if (v.storage_buffer.stage != SG_SHADERSTAGE_NONE) {
            w.putU8(static_cast<uint8_t>(i));
            w.putU8(2); // storage buffer view
            w.putU8(static_cast<uint8_t>(v.storage_buffer.stage));
            w.putU8(v.storage_buffer.readonly ? 1 : 0);
            w.putU8(v.storage_buffer.hlsl_register_t_n);
            w.putU8(v.storage_buffer.hlsl_register_u_n);
            w.putU8(v.storage_buffer.msl_buffer_n);
            w.putU8(v.storage_buffer.wgsl_group1_binding_n);
            w.putU8(v.storage_buffer.spirv_set1_binding_n);
            w.putU8(v.storage_buffer.glsl_binding_n);
        } else if (v.storage_image.stage != SG_SHADERSTAGE_NONE) {
            w.putU8(static_cast<uint8_t>(i));
            w.putU8(3); // storage image view
            w.putU8(static_cast<uint8_t>(v.storage_image.stage));
            w.putU8(static_cast<uint8_t>(v.storage_image.image_type));
            w.putU16(static_cast<uint16_t>(v.storage_image.access_format));
            w.putU8(v.storage_image.writeonly ? 1 : 0);
            w.putU8(v.storage_image.hlsl_register_u_n);
            w.putU8(v.storage_image.msl_texture_n);
            w.putU8(v.storage_image.wgsl_group1_binding_n);
            w.putU8(v.storage_image.spirv_set1_binding_n);
            w.putU8(v.storage_image.glsl_binding_n);
        }
    }

    // Samplers
    uint8_t nSmps = 0;
    for (int i = 0; i < SG_MAX_SAMPLER_BINDSLOTS; ++i) {
        if (d.samplers[i].stage != SG_SHADERSTAGE_NONE) ++nSmps;
    }
    w.putU8(nSmps);
    for (int i = 0; i < SG_MAX_SAMPLER_BINDSLOTS; ++i) {
        const auto& s = d.samplers[i];
        if (s.stage == SG_SHADERSTAGE_NONE) continue;
        w.putU8(static_cast<uint8_t>(i));
        w.putU8(static_cast<uint8_t>(s.stage));
        w.putU8(static_cast<uint8_t>(s.sampler_type));
        w.putU8(s.hlsl_register_s_n);
        w.putU8(s.msl_sampler_n);
        w.putU8(s.wgsl_group1_binding_n);
        w.putU8(s.spirv_set1_binding_n);
    }

    // Texture-sampler pairs
    uint8_t nPairs = 0;
    for (int i = 0; i < SG_MAX_TEXTURE_SAMPLER_PAIRS; ++i) {
        if (d.texture_sampler_pairs[i].stage != SG_SHADERSTAGE_NONE) ++nPairs;
    }
    w.putU8(nPairs);
    for (int i = 0; i < SG_MAX_TEXTURE_SAMPLER_PAIRS; ++i) {
        const auto& p = d.texture_sampler_pairs[i];
        if (p.stage == SG_SHADERSTAGE_NONE) continue;
        w.putU8(static_cast<uint8_t>(i));
        w.putU8(static_cast<uint8_t>(p.stage));
        w.putU8(p.view_slot);
        w.putU8(p.sampler_slot);
        w.putStr(p.glsl_name);
    }

    w.putI32(d.mtl_threads_per_threadgroup.x);
    w.putI32(d.mtl_threads_per_threadgroup.y);
    w.putI32(d.mtl_threads_per_threadgroup.z);
    w.putStr(d.label);
}

void writeSgDestroyShader(Writer& w, uint32_t id) {
    w.putOp(Op::SgDestroyShader);
    w.putU32(id);
}

bool readSgMakeShader(Reader::Cursor& c, const Cache& cache, uint32_t& id,
                      uint8_t& outWireBackend, OwnedShaderDesc& out) {
    out = OwnedShaderDesc{};
    id = c.u32();
    outWireBackend = c.u8();
    if (!c.ok) return false;
    if (!readShaderFuncRef(c, cache, out, out.desc.vertex_func, out.vsBytes)) return false;
    if (!readShaderFuncRef(c, cache, out, out.desc.fragment_func, out.fsBytes)) return false;
    if (!readShaderFuncRef(c, cache, out, out.desc.compute_func, out.csBytes)) return false;

    const uint8_t nAttrs = c.u8();
    for (uint8_t k = 0; k < nAttrs; ++k) {
        const uint8_t idx = c.u8();
        if (!c.ok || idx >= SG_MAX_VERTEX_ATTRIBUTES) return false;
        auto& a = out.desc.attrs[idx];
        a.base_type = static_cast<sg_shader_attr_base_type>(c.u8());
        a.glsl_name = out.intern(c.str());
        a.hlsl_sem_name = out.intern(c.str());
        a.hlsl_sem_index = c.u8();
    }

    const uint8_t nUbs = c.u8();
    for (uint8_t k = 0; k < nUbs; ++k) {
        const uint8_t idx = c.u8();
        if (!c.ok || idx >= SG_MAX_UNIFORMBLOCK_BINDSLOTS) return false;
        auto& ub = out.desc.uniform_blocks[idx];
        ub.stage = static_cast<sg_shader_stage>(c.u8());
        ub.size = c.u32();
        ub.hlsl_register_b_n = c.u8();
        ub.msl_buffer_n = c.u8();
        ub.wgsl_group0_binding_n = c.u8();
        ub.spirv_set0_binding_n = c.u8();
        ub.layout = static_cast<sg_uniform_layout>(c.u8());
        const uint8_t nGu = c.u8();
        for (uint8_t m = 0; m < nGu; ++m) {
            const uint8_t j = c.u8();
            if (!c.ok || j >= SG_MAX_UNIFORMBLOCK_MEMBERS) return false;
            ub.glsl_uniforms[j].type = static_cast<sg_uniform_type>(c.u8());
            ub.glsl_uniforms[j].array_count = c.u16();
            ub.glsl_uniforms[j].glsl_name = out.intern(c.str());
        }
    }

    const uint8_t nViews = c.u8();
    for (uint8_t k = 0; k < nViews; ++k) {
        const uint8_t idx = c.u8();
        const uint8_t kind = c.u8();
        if (!c.ok || idx >= SG_MAX_VIEW_BINDSLOTS) return false;
        auto& v = out.desc.views[idx];
        if (kind == 1) {
            v.texture.stage = static_cast<sg_shader_stage>(c.u8());
            v.texture.image_type = static_cast<sg_image_type>(c.u8());
            v.texture.sample_type = static_cast<sg_image_sample_type>(c.u8());
            v.texture.multisampled = c.u8() != 0;
            v.texture.hlsl_register_t_n = c.u8();
            v.texture.msl_texture_n = c.u8();
            v.texture.wgsl_group1_binding_n = c.u8();
            v.texture.spirv_set1_binding_n = c.u8();
        } else if (kind == 2) {
            v.storage_buffer.stage = static_cast<sg_shader_stage>(c.u8());
            v.storage_buffer.readonly = c.u8() != 0;
            v.storage_buffer.hlsl_register_t_n = c.u8();
            v.storage_buffer.hlsl_register_u_n = c.u8();
            v.storage_buffer.msl_buffer_n = c.u8();
            v.storage_buffer.wgsl_group1_binding_n = c.u8();
            v.storage_buffer.spirv_set1_binding_n = c.u8();
            v.storage_buffer.glsl_binding_n = c.u8();
        } else if (kind == 3) {
            v.storage_image.stage = static_cast<sg_shader_stage>(c.u8());
            v.storage_image.image_type = static_cast<sg_image_type>(c.u8());
            v.storage_image.access_format = static_cast<sg_pixel_format>(c.u16());
            v.storage_image.writeonly = c.u8() != 0;
            v.storage_image.hlsl_register_u_n = c.u8();
            v.storage_image.msl_texture_n = c.u8();
            v.storage_image.wgsl_group1_binding_n = c.u8();
            v.storage_image.spirv_set1_binding_n = c.u8();
            v.storage_image.glsl_binding_n = c.u8();
        } else {
            return false;
        }
    }

    const uint8_t nSmps = c.u8();
    for (uint8_t k = 0; k < nSmps; ++k) {
        const uint8_t idx = c.u8();
        if (!c.ok || idx >= SG_MAX_SAMPLER_BINDSLOTS) return false;
        auto& s = out.desc.samplers[idx];
        s.stage = static_cast<sg_shader_stage>(c.u8());
        s.sampler_type = static_cast<sg_sampler_type>(c.u8());
        s.hlsl_register_s_n = c.u8();
        s.msl_sampler_n = c.u8();
        s.wgsl_group1_binding_n = c.u8();
        s.spirv_set1_binding_n = c.u8();
    }

    const uint8_t nPairs = c.u8();
    for (uint8_t k = 0; k < nPairs; ++k) {
        const uint8_t idx = c.u8();
        if (!c.ok || idx >= SG_MAX_TEXTURE_SAMPLER_PAIRS) return false;
        auto& p = out.desc.texture_sampler_pairs[idx];
        p.stage = static_cast<sg_shader_stage>(c.u8());
        p.view_slot = c.u8();
        p.sampler_slot = c.u8();
        p.glsl_name = out.intern(c.str());
    }

    out.desc.mtl_threads_per_threadgroup.x = c.i32();
    out.desc.mtl_threads_per_threadgroup.y = c.i32();
    out.desc.mtl_threads_per_threadgroup.z = c.i32();
    out.desc.label = out.intern(c.str());
    return c.ok;
}

// ── Pipeline ops ─────────────────────────────────────────────────────────────

void writeSgMakePipeline(Writer& w, uint32_t id, const sg_pipeline_desc& d) {
    w.putOp(Op::SgMakePipeline);
    w.putU32(id);
    w.putU8(d.compute ? 1 : 0);
    w.putU32(d.shader.id);

    // Vertex buffer layouts (sparse)
    uint8_t nBufs = 0;
    for (int i = 0; i < SG_MAX_VERTEXBUFFER_BINDSLOTS; ++i) {
        const auto& b = d.layout.buffers[i];
        if (b.stride != 0 || b.step_func != _SG_VERTEXSTEP_DEFAULT || b.step_rate != 0)
            ++nBufs;
    }
    w.putU8(nBufs);
    for (int i = 0; i < SG_MAX_VERTEXBUFFER_BINDSLOTS; ++i) {
        const auto& b = d.layout.buffers[i];
        if (b.stride != 0 || b.step_func != _SG_VERTEXSTEP_DEFAULT || b.step_rate != 0) {
            w.putU8(static_cast<uint8_t>(i));
            w.putI32(b.stride);
            w.putU8(static_cast<uint8_t>(b.step_func));
            w.putI32(b.step_rate);
        }
    }

    // Vertex attrs (sparse)
    uint8_t nAttrs = 0;
    for (int i = 0; i < SG_MAX_VERTEX_ATTRIBUTES; ++i) {
        if (d.layout.attrs[i].format != SG_VERTEXFORMAT_INVALID) ++nAttrs;
    }
    w.putU8(nAttrs);
    for (int i = 0; i < SG_MAX_VERTEX_ATTRIBUTES; ++i) {
        const auto& a = d.layout.attrs[i];
        if (a.format == SG_VERTEXFORMAT_INVALID) continue;
        w.putU8(static_cast<uint8_t>(i));
        w.putU8(static_cast<uint8_t>(a.buffer_index));
        w.putI32(a.offset);
        w.putU8(static_cast<uint8_t>(a.format));
    }

    // Depth state
    w.putU16(static_cast<uint16_t>(d.depth.pixel_format));
    w.putU8(static_cast<uint8_t>(d.depth.compare));
    w.putU8(d.depth.write_enabled ? 1 : 0);
    w.putF32(d.depth.bias);
    w.putF32(d.depth.bias_slope_scale);
    w.putF32(d.depth.bias_clamp);

    // Stencil state
    w.putU8(d.stencil.enabled ? 1 : 0);
    writeStencilFace(w, d.stencil.front);
    writeStencilFace(w, d.stencil.back);
    w.putU8(d.stencil.read_mask);
    w.putU8(d.stencil.write_mask);
    w.putU8(d.stencil.ref);

    // Color targets
    w.putU8(static_cast<uint8_t>(d.color_count));
    const int nColors = (d.color_count > 0 && d.color_count <= SG_MAX_COLOR_ATTACHMENTS)
                        ? d.color_count : 1;
    w.putU8(static_cast<uint8_t>(nColors));
    for (int i = 0; i < nColors; ++i) {
        const auto& ct = d.colors[i];
        w.putU16(static_cast<uint16_t>(ct.pixel_format));
        w.putU8(static_cast<uint8_t>(ct.write_mask));
        w.putU8(ct.blend.enabled ? 1 : 0);
        w.putU8(static_cast<uint8_t>(ct.blend.src_factor_rgb));
        w.putU8(static_cast<uint8_t>(ct.blend.dst_factor_rgb));
        w.putU8(static_cast<uint8_t>(ct.blend.op_rgb));
        w.putU8(static_cast<uint8_t>(ct.blend.src_factor_alpha));
        w.putU8(static_cast<uint8_t>(ct.blend.dst_factor_alpha));
        w.putU8(static_cast<uint8_t>(ct.blend.op_alpha));
    }

    w.putU8(static_cast<uint8_t>(d.primitive_type));
    w.putU8(static_cast<uint8_t>(d.index_type));
    w.putU8(static_cast<uint8_t>(d.cull_mode));
    w.putU8(static_cast<uint8_t>(d.face_winding));
    w.putU8(static_cast<uint8_t>(d.sample_count));
    w.putF32(d.blend_color.r);
    w.putF32(d.blend_color.g);
    w.putF32(d.blend_color.b);
    w.putF32(d.blend_color.a);
    w.putU8(d.alpha_to_coverage_enabled ? 1 : 0);
}

void writeSgDestroyPipeline(Writer& w, uint32_t id) {
    w.putOp(Op::SgDestroyPipeline);
    w.putU32(id);
}

bool readSgMakePipeline(Reader::Cursor& c, uint32_t& id, sg_pipeline_desc& d) {
    d = {};
    id = c.u32();
    d.compute = c.u8() != 0;
    d.shader.id = c.u32();

    const uint8_t nBufs = c.u8();
    for (uint8_t k = 0; k < nBufs; ++k) {
        const uint8_t idx = c.u8();
        if (!c.ok || idx >= SG_MAX_VERTEXBUFFER_BINDSLOTS) return false;
        d.layout.buffers[idx].stride = c.i32();
        d.layout.buffers[idx].step_func = static_cast<sg_vertex_step>(c.u8());
        d.layout.buffers[idx].step_rate = c.i32();
    }

    const uint8_t nAttrs = c.u8();
    for (uint8_t k = 0; k < nAttrs; ++k) {
        const uint8_t idx = c.u8();
        if (!c.ok || idx >= SG_MAX_VERTEX_ATTRIBUTES) return false;
        d.layout.attrs[idx].buffer_index = c.u8();
        d.layout.attrs[idx].offset = c.i32();
        d.layout.attrs[idx].format = static_cast<sg_vertex_format>(c.u8());
    }

    d.depth.pixel_format = static_cast<sg_pixel_format>(c.u16());
    d.depth.compare = static_cast<sg_compare_func>(c.u8());
    d.depth.write_enabled = c.u8() != 0;
    d.depth.bias = c.f32();
    d.depth.bias_slope_scale = c.f32();
    d.depth.bias_clamp = c.f32();

    d.stencil.enabled = c.u8() != 0;
    readStencilFace(c, d.stencil.front);
    readStencilFace(c, d.stencil.back);
    d.stencil.read_mask = c.u8();
    d.stencil.write_mask = c.u8();
    d.stencil.ref = c.u8();

    d.color_count = c.u8();
    const uint8_t nColors = c.u8();
    if (!c.ok || nColors > SG_MAX_COLOR_ATTACHMENTS) return false;
    for (uint8_t i = 0; i < nColors; ++i) {
        auto& ct = d.colors[i];
        ct.pixel_format = static_cast<sg_pixel_format>(c.u16());
        ct.write_mask = static_cast<sg_color_mask>(c.u8());
        ct.blend.enabled = c.u8() != 0;
        ct.blend.src_factor_rgb = static_cast<sg_blend_factor>(c.u8());
        ct.blend.dst_factor_rgb = static_cast<sg_blend_factor>(c.u8());
        ct.blend.op_rgb = static_cast<sg_blend_op>(c.u8());
        ct.blend.src_factor_alpha = static_cast<sg_blend_factor>(c.u8());
        ct.blend.dst_factor_alpha = static_cast<sg_blend_factor>(c.u8());
        ct.blend.op_alpha = static_cast<sg_blend_op>(c.u8());
    }

    d.primitive_type = static_cast<sg_primitive_type>(c.u8());
    d.index_type = static_cast<sg_index_type>(c.u8());
    d.cull_mode = static_cast<sg_cull_mode>(c.u8());
    d.face_winding = static_cast<sg_face_winding>(c.u8());
    d.sample_count = c.u8();
    d.blend_color.r = c.f32();
    d.blend_color.g = c.f32();
    d.blend_color.b = c.f32();
    d.blend_color.a = c.f32();
    d.alpha_to_coverage_enabled = c.u8() != 0;
    return c.ok;
}

// ── Pass & Draw ops ──────────────────────────────────────────────────────────

void writeSgBeginPass(Writer& w, const sg_pass& pass) {
    bool hasAttachments = (pass.attachments.depth_stencil.id != SG_INVALID_ID);
    for (int i = 0; i < SG_MAX_COLOR_ATTACHMENTS; ++i) {
        if (pass.attachments.colors[i].id != SG_INVALID_ID ||
            pass.attachments.resolves[i].id != SG_INVALID_ID) {
            hasAttachments = true;
            break;
        }
    }
    const bool isSwapchain = !pass.compute && !hasAttachments;

    w.putOp(Op::SgBeginPass);
    uint8_t flags = 0;
    if (isSwapchain) flags |= 1u << 0;
    if (pass.compute) flags |= 1u << 1;
    w.putU8(flags);

    // Pass action
    for (int i = 0; i < SG_MAX_COLOR_ATTACHMENTS; ++i) {
        const auto& ca = pass.action.colors[i];
        w.putU8(static_cast<uint8_t>(ca.load_action));
        w.putU8(static_cast<uint8_t>(ca.store_action));
        w.putF32(ca.clear_value.r);
        w.putF32(ca.clear_value.g);
        w.putF32(ca.clear_value.b);
        w.putF32(ca.clear_value.a);
    }
    w.putU8(static_cast<uint8_t>(pass.action.depth.load_action));
    w.putU8(static_cast<uint8_t>(pass.action.depth.store_action));
    w.putF32(pass.action.depth.clear_value);
    w.putU8(static_cast<uint8_t>(pass.action.stencil.load_action));
    w.putU8(static_cast<uint8_t>(pass.action.stencil.store_action));
    w.putU8(pass.action.stencil.clear_value);

    if (!isSwapchain && !pass.compute) {
        for (int i = 0; i < SG_MAX_COLOR_ATTACHMENTS; ++i) {
            w.putU32(pass.attachments.colors[i].id);
            w.putU32(pass.attachments.resolves[i].id);
        }
        w.putU32(pass.attachments.depth_stencil.id);
    }
}

void writeSgEndPass(Writer& w) { w.putOp(Op::SgEndPass); }
void writeSgCommit(Writer& w) { w.putOp(Op::SgCommit); }

void writeSgApplyViewport(Writer& w, float x, float y, float width, float height,
                          bool originTopLeft) {
    w.putOp(Op::SgApplyViewport);
    w.putF32(x);
    w.putF32(y);
    w.putF32(width);
    w.putF32(height);
    w.putU8(originTopLeft ? 1 : 0);
}

void writeSgApplyScissor(Writer& w, float x, float y, float width, float height,
                         bool originTopLeft) {
    w.putOp(Op::SgApplyScissor);
    w.putF32(x);
    w.putF32(y);
    w.putF32(width);
    w.putF32(height);
    w.putU8(originTopLeft ? 1 : 0);
}

void writeSgApplyPipeline(Writer& w, uint32_t pipelineId) {
    w.putOp(Op::SgApplyPipeline);
    w.putU32(pipelineId);
}

void writeSgApplyBindings(Writer& w, const sg_bindings& b) {
    w.putOp(Op::SgApplyBindings);
    uint8_t vbMask = 0;
    for (int i = 0; i < SG_MAX_VERTEXBUFFER_BINDSLOTS; ++i) {
        if (b.vertex_buffers[i].id != SG_INVALID_ID) vbMask |= uint8_t(1u << i);
    }
    w.putU8(vbMask);
    for (int i = 0; i < SG_MAX_VERTEXBUFFER_BINDSLOTS; ++i) {
        if (vbMask & (1u << i)) {
            w.putU32(b.vertex_buffers[i].id);
            w.putI32(b.vertex_buffer_offsets[i]);
        }
    }
    w.putU32(b.index_buffer.id);
    w.putI32(b.index_buffer_offset);

    uint8_t nViews = 0;
    for (int i = 0; i < SG_MAX_VIEW_BINDSLOTS; ++i) {
        if (b.views[i].id != SG_INVALID_ID) ++nViews;
    }
    w.putU8(nViews);
    for (int i = 0; i < SG_MAX_VIEW_BINDSLOTS; ++i) {
        if (b.views[i].id != SG_INVALID_ID) {
            w.putU8(static_cast<uint8_t>(i));
            w.putU32(b.views[i].id);
        }
    }

    uint8_t nSmps = 0;
    for (int i = 0; i < SG_MAX_SAMPLER_BINDSLOTS; ++i) {
        if (b.samplers[i].id != SG_INVALID_ID) ++nSmps;
    }
    w.putU8(nSmps);
    for (int i = 0; i < SG_MAX_SAMPLER_BINDSLOTS; ++i) {
        if (b.samplers[i].id != SG_INVALID_ID) {
            w.putU8(static_cast<uint8_t>(i));
            w.putU32(b.samplers[i].id);
        }
    }
}

void writeSgApplyUniforms(Writer& w, uint8_t ubSlot, const void* data, size_t size) {
    w.putOp(Op::SgApplyUniforms);
    w.putU8(ubSlot);
    w.putU32(static_cast<uint32_t>(size));
    w.putBytes(data, size);
}

void writeSgDraw(Writer& w, int32_t baseElement, int32_t numElements,
                 int32_t numInstances) {
    w.putOp(Op::SgDraw);
    w.putI32(baseElement);
    w.putI32(numElements);
    w.putI32(numInstances);
}

void writeSgResetStateCache(Writer& w) {
    w.putOp(Op::SgResetStateCache);
}

bool readSgBeginPass(Reader::Cursor& c, DecodedPass& out) {
    out = DecodedPass{};
    const uint8_t flags = c.u8();
    out.isSwapchain = (flags & (1u << 0)) != 0;
    out.compute = (flags & (1u << 1)) != 0;

    for (int i = 0; i < SG_MAX_COLOR_ATTACHMENTS; ++i) {
        auto& ca = out.action.colors[i];
        ca.load_action = static_cast<sg_load_action>(c.u8());
        ca.store_action = static_cast<sg_store_action>(c.u8());
        ca.clear_value.r = c.f32();
        ca.clear_value.g = c.f32();
        ca.clear_value.b = c.f32();
        ca.clear_value.a = c.f32();
    }
    out.action.depth.load_action = static_cast<sg_load_action>(c.u8());
    out.action.depth.store_action = static_cast<sg_store_action>(c.u8());
    out.action.depth.clear_value = c.f32();
    out.action.stencil.load_action = static_cast<sg_load_action>(c.u8());
    out.action.stencil.store_action = static_cast<sg_store_action>(c.u8());
    out.action.stencil.clear_value = c.u8();

    if (!out.isSwapchain && !out.compute) {
        for (int i = 0; i < SG_MAX_COLOR_ATTACHMENTS; ++i) {
            out.attachments.colors[i].id = c.u32();
            out.attachments.resolves[i].id = c.u32();
        }
        out.attachments.depth_stencil.id = c.u32();
    }
    return c.ok;
}

bool readSgApplyViewport(Reader::Cursor& c, float& x, float& y, float& w,
                         float& h, bool& originTopLeft) {
    x = c.f32();
    y = c.f32();
    w = c.f32();
    h = c.f32();
    originTopLeft = c.u8() != 0;
    return c.ok;
}

bool readSgApplyScissor(Reader::Cursor& c, float& x, float& y, float& w,
                        float& h, bool& originTopLeft) {
    x = c.f32();
    y = c.f32();
    w = c.f32();
    h = c.f32();
    originTopLeft = c.u8() != 0;
    return c.ok;
}

bool readSgApplyBindings(Reader::Cursor& c, sg_bindings& b) {
    b = {};
    const uint8_t vbMask = c.u8();
    for (int i = 0; i < SG_MAX_VERTEXBUFFER_BINDSLOTS; ++i) {
        if (vbMask & (1u << i)) {
            b.vertex_buffers[i].id = c.u32();
            b.vertex_buffer_offsets[i] = c.i32();
        }
    }
    b.index_buffer.id = c.u32();
    b.index_buffer_offset = c.i32();

    const uint8_t nViews = c.u8();
    for (uint8_t k = 0; k < nViews; ++k) {
        const uint8_t slot = c.u8();
        if (!c.ok || slot >= SG_MAX_VIEW_BINDSLOTS) return false;
        b.views[slot].id = c.u32();
    }

    const uint8_t nSmps = c.u8();
    for (uint8_t k = 0; k < nSmps; ++k) {
        const uint8_t slot = c.u8();
        if (!c.ok || slot >= SG_MAX_SAMPLER_BINDSLOTS) return false;
        b.samplers[slot].id = c.u32();
    }
    return c.ok;
}

bool readSgApplyUniforms(Reader::Cursor& c, uint8_t& ubSlot,
                         std::span<const uint8_t>& outData) {
    ubSlot = c.u8();
    const uint32_t sz = c.u32();
    outData = c.bytes(sz);
    return c.ok;
}

bool readSgDraw(Reader::Cursor& c, int32_t& baseElement, int32_t& numElements,
                int32_t& numInstances) {
    baseElement = c.i32();
    numElements = c.i32();
    numInstances = c.i32();
    return c.ok;
}

} // namespace spyder::cmdstream
