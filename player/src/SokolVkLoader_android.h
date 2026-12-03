// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Dynamic Vulkan loader for libspydersokol-vk.so (🎯T256.3), adapted from ge's
// src/render/ge_vk_loader.h (🎯T107).
//
// sokol's Vulkan backend calls 1.1/1.2/1.3 core functions as plain symbols.
// Android's libvulkan.so stub only exports those on recent OS versions, so a
// .so that linked them directly would fail to load on capable-driver-but-older
// OS devices. The backend .so therefore compiles with VK_NO_PROTOTYPES and
// resolves every vk* through this table: vkGetInstanceProcAddr comes from
// dlopen("libvulkan.so") + dlsym, everything else from
// vkGetInstanceProcAddr(instance, name), which returns instance-, physical-
// device- and device-level commands alike.
//
// SPYDER_VK_FUNCS lists what the vendored sokol calls (vkGetInstanceProcAddr is
// the bootstrap, handled separately). The .so links with -Wl,--no-undefined,
// so a sokol bump that calls a new vk* fails the build: add it here.

#ifndef SPYDER_SOKOL_VK_LOADER_H
#define SPYDER_SOKOL_VK_LOADER_H

#define SPYDER_VK_FUNCS(X) \
    X(vkAllocateCommandBuffers) \
    X(vkAllocateMemory) \
    X(vkBeginCommandBuffer) \
    X(vkBindBufferMemory) \
    X(vkBindImageMemory) \
    X(vkCmdBeginRendering) \
    X(vkCmdBindIndexBuffer) \
    X(vkCmdBindPipeline) \
    X(vkCmdBindVertexBuffers) \
    X(vkCmdCopyBuffer) \
    X(vkCmdCopyBufferToImage2) \
    X(vkCmdDispatch) \
    X(vkCmdDraw) \
    X(vkCmdDrawIndexed) \
    X(vkCmdEndRendering) \
    X(vkCmdPipelineBarrier2) \
    X(vkCmdSetScissor) \
    X(vkCmdSetViewport) \
    X(vkCreateBuffer) \
    X(vkCreateCommandPool) \
    X(vkCreateComputePipelines) \
    X(vkCreateDescriptorSetLayout) \
    X(vkCreateFence) \
    X(vkCreateGraphicsPipelines) \
    X(vkCreateImage) \
    X(vkCreateImageView) \
    X(vkCreatePipelineLayout) \
    X(vkCreateSampler) \
    X(vkCreateShaderModule) \
    X(vkDestroyBuffer) \
    X(vkDestroyCommandPool) \
    X(vkDestroyDescriptorSetLayout) \
    X(vkDestroyFence) \
    X(vkDestroyImage) \
    X(vkDestroyImageView) \
    X(vkDestroyPipeline) \
    X(vkDestroyPipelineLayout) \
    X(vkDestroySampler) \
    X(vkDestroyShaderModule) \
    X(vkDeviceWaitIdle) \
    X(vkEndCommandBuffer) \
    X(vkFreeMemory) \
    X(vkGetBufferDeviceAddress) \
    X(vkGetBufferMemoryRequirements) \
    X(vkGetDeviceProcAddr) \
    X(vkGetImageMemoryRequirements) \
    X(vkGetPhysicalDeviceFeatures2) \
    X(vkGetPhysicalDeviceFormatProperties) \
    X(vkGetPhysicalDeviceImageFormatProperties2) \
    X(vkGetPhysicalDeviceMemoryProperties) \
    X(vkGetPhysicalDeviceProperties2) \
    X(vkMapMemory) \
    X(vkQueueSubmit) \
    X(vkQueueWaitIdle) \
    X(vkResetCommandBuffer) \
    X(vkResetFences) \
    X(vkUnmapMemory) \
    X(vkWaitForFences) \

// Resolves the table; call once after the VkInstance exists, before sg_setup.
// Returns false when libvulkan.so or vkGetInstanceProcAddr is unavailable, or a
// listed entry point resolves to NULL.
#ifdef __cplusplus
extern "C"
#endif
bool spyder_sokol_vk_init_loader(VkInstance instance);

#endif // SPYDER_SOKOL_VK_LOADER_H
