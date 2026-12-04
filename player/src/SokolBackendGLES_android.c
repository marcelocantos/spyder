// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// libspydersokol-gles.so (🎯T256.3) — the GLES3 sokol_gfx backend behind one
// exported entry point, adapted from ge's SokolBackendGLES_android.c (🎯T107).
// All sg_* and sokol's GLES implementation compile here with hidden
// visibility; only spyder_sokol_bind_gles() is exported. libmain's forwarder
// shim (sokol_dispatch/spyder_sokol_dispatch.c) calls through the table it
// returns. sokol issues GL calls against the context SokolSurface_android.cpp
// made current; this .so owns no window or context.

#define SOKOL_GLES3
#include "spyder_sokol_dispatch.h"  // spyder_sg_api + sokol_gfx.h public API

#define SOKOL_IMPL
#include "sokol_gfx.h"              // IMPL only (public section already guarded)

__attribute__((visibility("default")))
const spyder_sg_api* spyder_sokol_bind_gles(void) {
    static spyder_sg_api a;
    spyder_sg_api* _a = &a;
#include "spyder_sokol_fill.inc"    // _a->sg_X = sg_X;  (this .so's hidden impl)
    return &a;
}

// 🎯T220 GPU frame time (GL timer queries on this context).
#include "GpuTimerGLES_android.inc"
