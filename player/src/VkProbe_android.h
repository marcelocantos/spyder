// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Vulkan capability probe for the Android player (🎯T256.3). See
// VkProbe_android.c. Pure C against libvulkan (only vkGetInstanceProcAddr is
// linked), no sokol / SDL dependencies.

#ifndef SPYDER_VKPROBE_ANDROID_H
#define SPYDER_VKPROBE_ANDROID_H

#include <stdint.h>
#include <vulkan/vulkan.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef enum { SPYDER_VK_ACCEPT = 0, SPYDER_VK_REJECT = 1 } spyder_vk_verdict;

typedef struct {
    spyder_vk_verdict verdict;
    char     device_name[256];
    uint32_t instance_version;
    uint32_t device_api_version;
    int      has_descriptor_buffer_ext;
    int      feat_descriptor_buffer;
    int      feat_buffer_device_address;
    int      feat_dynamic_rendering;
    int      feat_synchronization2;
    int      has_graphics_queue;
    int      has_debug_utils_ext;   // informational: sokol labels objects
    char     reject_reasons[512];   // empty when ACCEPT
} spyder_vk_result;

// Fills *out and returns its verdict. Safe to call on any device.
spyder_vk_verdict spyder_vk_probe(spyder_vk_result* out);

#ifdef __cplusplus
}
#endif

#endif // SPYDER_VKPROBE_ANDROID_H
