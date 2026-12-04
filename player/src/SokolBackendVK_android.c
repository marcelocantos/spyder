// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// libspydersokol-vk.so (🎯T256.3) — the Vulkan sokol_gfx backend, adapted from
// ge's SokolBackendVK_android.c (🎯T107). Mirror of the GLES backend: all sg_*
// and sokol's Vulkan implementation compile here with hidden visibility.
// SokolSurface_android.cpp owns the instance, device and swapchain and hands
// the handles to sg_setup / sg_begin_pass through the public structs.
//
// Exports:
//   spyder_sokol_bind_vk()         → this .so's sg_* table
//   spyder_sokol_vk_init_loader()  → resolves sokol's vk* pointers (see
//                                    SokolVkLoader_android.h); call once after
//                                    the VkInstance exists, before sg_setup.
//
// The loader dlopen()s libvulkan.so instead of linking it, so this .so loads on
// every device; devices the probe rejects never call into it.

// VK_NO_PROTOTYPES before any vulkan.h include: every vk* becomes a function
// pointer this file owns rather than a symbol the libvulkan stub may lack.
#define VK_NO_PROTOTYPES
#include <vulkan/vulkan.h>
#include <dlfcn.h>
#include <stdbool.h>
#include <stddef.h>

#include "SokolVkLoader_android.h"

// Storage for sokol's Vulkan entry points, defined before sokol's IMPL so its
// vk* calls bind to these. Hidden (-fvisibility=hidden) so they never clash
// with the real libvulkan symbols libmain links for the swapchain glue.
PFN_vkGetInstanceProcAddr vkGetInstanceProcAddr = NULL;
#define X(name) PFN_##name name = NULL;
SPYDER_VK_FUNCS(X)
#undef X

__attribute__((visibility("default")))
bool spyder_sokol_vk_init_loader(VkInstance instance) {
    if (vkGetInstanceProcAddr == NULL) {
        void* lib = dlopen("libvulkan.so", RTLD_NOW | RTLD_LOCAL);
        if (lib == NULL) return false;
        vkGetInstanceProcAddr =
            (PFN_vkGetInstanceProcAddr)dlsym(lib, "vkGetInstanceProcAddr");
        if (vkGetInstanceProcAddr == NULL) return false;
    }
    bool ok = true;
#define X(name) \
    name = (PFN_##name)vkGetInstanceProcAddr(instance, #name); \
    if (name == NULL) ok = false;
    SPYDER_VK_FUNCS(X)
#undef X
    return ok;
}

#define SOKOL_VULKAN
#include "spyder_sokol_dispatch.h"  // spyder_sg_api + sokol_gfx.h public API

#define SOKOL_IMPL
#include "sokol_gfx.h"              // IMPL only (public section already guarded)

__attribute__((visibility("default")))
const spyder_sg_api* spyder_sokol_bind_vk(void) {
    static spyder_sg_api a;
    spyder_sg_api* _a = &a;
#include "spyder_sokol_fill.inc"    // _a->sg_X = sg_X;  (this .so's hidden impl)
    return &a;
}

// 🎯T220 GPU frame time (needs this .so's sokol IMPL state).
#include "GpuTimerVK_android.inc"
