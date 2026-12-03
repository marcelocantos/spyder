// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Vulkan capability probe for the Android player (🎯T256.3), adapted from ge's
// tools/vkprobe/ge_vkprobe.c (🎯T107). Decides, before any sokol backend is
// bound, whether this device clears the sokol-Vulkan bar:
//
//   • Vulkan instance >= 1.1            (needed to call Features2)
//   • physical-device API   >= 1.3      (sokol uses 1.3-era entry points)
//   • VK_EXT_descriptor_buffer extension AND descriptorBuffer feature
//   • bufferDeviceAddress feature       (Vulkan 1.2)
//   • dynamicRendering    feature       (Vulkan 1.3)
//   • synchronization2    feature       (Vulkan 1.3)
//   • a graphics-capable queue family
//
// Surface checks (present queue, format, swapchain) happen in the real
// swapchain bring-up in SokolSurface_android.cpp; any failure there falls back
// to GLES3 too.

#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <vulkan/vulkan.h>

#include "VkProbe_android.h"

// Extension name macros may be absent on very old headers; pin literals.
#ifndef VK_EXT_DESCRIPTOR_BUFFER_EXTENSION_NAME
#define VK_EXT_DESCRIPTOR_BUFFER_EXTENSION_NAME "VK_EXT_descriptor_buffer"
#endif
#ifndef VK_EXT_DEBUG_UTILS_EXTENSION_NAME
#define VK_EXT_DEBUG_UTILS_EXTENSION_NAME "VK_EXT_debug_utils"
#endif

static void add_reason(spyder_vk_result* r, const char* why) {
    if (r->reject_reasons[0]) strncat(r->reject_reasons, "; ",
                                      sizeof r->reject_reasons - strlen(r->reject_reasons) - 1);
    strncat(r->reject_reasons, why, sizeof r->reject_reasons - strlen(r->reject_reasons) - 1);
}

static int has_ext(const VkExtensionProperties* exts, uint32_t n, const char* name) {
    for (uint32_t i = 0; i < n; ++i)
        if (strcmp(exts[i].extensionName, name) == 0) return 1;
    return 0;
}

// Vulkan 1.1+ entry points are NOT exported by the Android `libvulkan.so` stub
// at low API levels (the platform only stubs 1.0). Directly linking them forces
// minSdk up to the platform that first stubbed them — the "forced API 35"
// problem the experiment hit. We instead resolve everything past vkCreateInstance
// through vkGetInstanceProcAddr (the one symbol we link, 1.0), so a single
// low-minSdk probe binary runs everywhere and simply rejects devices whose
// runtime returns NULL for a 1.1 entry point.
static PFN_vkEnumerateInstanceVersion          p_enumInstanceVersion;
static PFN_vkCreateInstance                     p_createInstance;
static PFN_vkDestroyInstance                    p_destroyInstance;
static PFN_vkEnumeratePhysicalDevices           p_enumPhysical;
static PFN_vkGetPhysicalDeviceProperties        p_getProps;
static PFN_vkEnumerateDeviceExtensionProperties p_enumDevExt;
static PFN_vkGetPhysicalDeviceFeatures2         p_getFeatures2;
static PFN_vkGetPhysicalDeviceQueueFamilyProperties p_getQueueFams;

#define LOAD(inst, var, name) (var = (PFN_##name)vkGetInstanceProcAddr((inst), #name))

// Evaluate one physical device against the contract. Returns 1 if it satisfies
// every Vulkan-accept requirement.
static int eval_device(VkPhysicalDevice pd, spyder_vk_result* r) {
    VkPhysicalDeviceProperties props;
    p_getProps(pd, &props);
    snprintf(r->device_name, sizeof r->device_name, "%s", props.deviceName);
    r->device_api_version = props.apiVersion;

    int ok = 1;

    // 1) physical-device API >= 1.3
    if (VK_API_VERSION_MAJOR(props.apiVersion) < 1 ||
        (VK_API_VERSION_MAJOR(props.apiVersion) == 1 &&
         VK_API_VERSION_MINOR(props.apiVersion) < 3)) {
        ok = 0; add_reason(r, "device Vulkan < 1.3");
    }

    // 2) device extensions: descriptor_buffer (required), debug_utils (info)
    uint32_t ext_n = 0;
    p_enumDevExt(pd, NULL, &ext_n, NULL);
    VkExtensionProperties* exts = calloc(ext_n ? ext_n : 1, sizeof *exts);
    p_enumDevExt(pd, NULL, &ext_n, exts);
    r->has_descriptor_buffer_ext = has_ext(exts, ext_n, VK_EXT_DESCRIPTOR_BUFFER_EXTENSION_NAME);
    r->has_debug_utils_ext       = has_ext(exts, ext_n, VK_EXT_DEBUG_UTILS_EXTENSION_NAME);
    free(exts);
    if (!r->has_descriptor_buffer_ext) { ok = 0; add_reason(r, "no VK_EXT_descriptor_buffer"); }

    // 3) feature chain: descriptorBuffer + bufferDeviceAddress + dynamicRendering + synchronization2
    VkPhysicalDeviceDescriptorBufferFeaturesEXT dbf = {
        .sType = VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_DESCRIPTOR_BUFFER_FEATURES_EXT };
    VkPhysicalDeviceVulkan13Features v13 = {
        .sType = VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_3_FEATURES, .pNext = &dbf };
    VkPhysicalDeviceVulkan12Features v12 = {
        .sType = VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_VULKAN_1_2_FEATURES, .pNext = &v13 };
    VkPhysicalDeviceFeatures2 f2 = {
        .sType = VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_FEATURES_2, .pNext = &v12 };
    p_getFeatures2(pd, &f2);
    r->feat_descriptor_buffer     = dbf.descriptorBuffer ? 1 : 0;
    r->feat_buffer_device_address = v12.bufferDeviceAddress ? 1 : 0;
    r->feat_dynamic_rendering     = v13.dynamicRendering ? 1 : 0;
    r->feat_synchronization2      = v13.synchronization2 ? 1 : 0;
    if (!r->feat_descriptor_buffer)     { ok = 0; add_reason(r, "no descriptorBuffer feature"); }
    if (!r->feat_buffer_device_address) { ok = 0; add_reason(r, "no bufferDeviceAddress feature"); }
    if (!r->feat_dynamic_rendering)     { ok = 0; add_reason(r, "no dynamicRendering feature"); }
    if (!r->feat_synchronization2)      { ok = 0; add_reason(r, "no synchronization2 feature"); }

    // 4) a graphics-capable queue family
    uint32_t q_n = 0;
    p_getQueueFams(pd, &q_n, NULL);
    VkQueueFamilyProperties* qs = calloc(q_n ? q_n : 1, sizeof *qs);
    p_getQueueFams(pd, &q_n, qs);
    for (uint32_t i = 0; i < q_n; ++i)
        if (qs[i].queueFlags & VK_QUEUE_GRAPHICS_BIT) { r->has_graphics_queue = 1; break; }
    free(qs);
    if (!r->has_graphics_queue) { ok = 0; add_reason(r, "no graphics queue family"); }

    return ok;
}

// Pure decision. Fills *out; returns its verdict. No surface checks (those run
// in-app). Safe to call on any device — it only *queries* 1.3 features, so it
// runs fine on a Vulkan 1.1 device (which it then rejects).
spyder_vk_verdict spyder_vk_probe(spyder_vk_result* out) {
    memset(out, 0, sizeof *out);
    out->verdict = SPYDER_VK_REJECT;

    // Global commands resolve with a NULL instance. A NULL result for
    // vkEnumerateInstanceVersion means a 1.0 loader → no Features2 → reject.
    LOAD(VK_NULL_HANDLE, p_enumInstanceVersion, vkEnumerateInstanceVersion);
    LOAD(VK_NULL_HANDLE, p_createInstance,      vkCreateInstance);
    if (!p_createInstance) { add_reason(out, "no vkCreateInstance"); return SPYDER_VK_REJECT; }
    if (p_enumInstanceVersion) p_enumInstanceVersion(&out->instance_version);
    else                       out->instance_version = VK_API_VERSION_1_0;
    if (VK_API_VERSION_MAJOR(out->instance_version) < 1 ||
        (VK_API_VERSION_MAJOR(out->instance_version) == 1 &&
         VK_API_VERSION_MINOR(out->instance_version) < 1)) {
        add_reason(out, "instance Vulkan < 1.1 (no Features2)");
        return SPYDER_VK_REJECT;
    }

    VkApplicationInfo app = { .sType = VK_STRUCTURE_TYPE_APPLICATION_INFO,
                              .pApplicationName = "spyder-player-vkprobe",
                              .apiVersion = out->instance_version };
    VkInstanceCreateInfo ici = { .sType = VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO,
                                 .pApplicationInfo = &app };
    VkInstance inst = VK_NULL_HANDLE;
    if (p_createInstance(&ici, NULL, &inst) != VK_SUCCESS) {
        add_reason(out, "vkCreateInstance failed");
        return SPYDER_VK_REJECT;
    }

    // Instance-level commands resolve against the live instance.
    LOAD(inst, p_destroyInstance, vkDestroyInstance);
    LOAD(inst, p_enumPhysical,    vkEnumeratePhysicalDevices);
    LOAD(inst, p_getProps,        vkGetPhysicalDeviceProperties);
    LOAD(inst, p_enumDevExt,      vkEnumerateDeviceExtensionProperties);
    LOAD(inst, p_getFeatures2,    vkGetPhysicalDeviceFeatures2);
    LOAD(inst, p_getQueueFams,    vkGetPhysicalDeviceQueueFamilyProperties);
    if (!p_enumPhysical || !p_getProps || !p_enumDevExt || !p_getFeatures2 ||
        !p_getQueueFams) {
        add_reason(out, "missing Vulkan 1.1 instance entry points");
        if (p_destroyInstance) p_destroyInstance(inst, NULL);
        return SPYDER_VK_REJECT;
    }

    uint32_t pd_n = 0;
    p_enumPhysical(inst, &pd_n, NULL);
    if (pd_n == 0) { add_reason(out, "no physical devices"); if (p_destroyInstance) p_destroyInstance(inst, NULL); return SPYDER_VK_REJECT; }
    VkPhysicalDevice* pds = calloc(pd_n, sizeof *pds);
    p_enumPhysical(inst, &pd_n, pds);

    // Accept iff any device satisfies the full contract; report that device,
    // else report the first device's failing reasons.
    spyder_vk_verdict v = SPYDER_VK_REJECT;
    for (uint32_t i = 0; i < pd_n; ++i) {
        spyder_vk_result tmp; memset(&tmp, 0, sizeof tmp);
        tmp.instance_version = out->instance_version;
        if (eval_device(pds[i], &tmp)) { *out = tmp; out->verdict = SPYDER_VK_ACCEPT; v = SPYDER_VK_ACCEPT; break; }
        if (i == 0) { *out = tmp; }   // keep first device's reasons for the log
    }
    out->verdict = v;
    free(pds);
    p_destroyInstance(inst, NULL);
    return v;
}

