// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T220 GPU frame time on Vulkan. Included at the end of
// SokolBackendVK_android.c, the .so that owns sokol's Vulkan IMPL, so it can
// record into sokol's own frame command buffers:
//   begin  vkCmdResetQueryPool in the frame's streaming-update command buffer
//          (submitted first in the same vkQueueSubmit, outside any render
//          pass), then a COLOR_ATTACHMENT_OUTPUT timestamp in the render
//          command buffer just before the frame's first pass begins (outside
//          it: a tiler resolves in-pass stamps at the pass's end). That stage
//          is the one sokol's submit waits at for the swapchain image, so the
//          wait for the display to hand an image back is not counted as GPU
//          work;
//   end    a BOTTOM_OF_PIPE timestamp before sg_commit submits it.
// Results are read a few frames later without waiting (a ring of slots).
// The extra entry points resolve through vkGetInstanceProcAddr like the rest
// of this .so; the timer disables itself if any is missing, the queue has no
// timestamp bits, or the pool cannot be made.

#define SPYDER_VKT_SLOTS 8

static struct {
    bool tried, ok;
    VkQueryPool pool;
    double periodNs;
    uint64_t mask;
    int state[SPYDER_VKT_SLOTS];  // 0 free, 1 recording, 2 submitted
    uint32_t next;
    int cur;                      // slot recording this frame, -1 none
    PFN_vkCreateQueryPool createPool;
    PFN_vkCmdResetQueryPool cmdReset;
    PFN_vkCmdWriteTimestamp cmdTimestamp;
    PFN_vkGetQueryPoolResults getResults;
} s_vkt = {.cur = -1};

static bool spyder_vkt_init(void) {
    if (s_vkt.tried) return s_vkt.ok;
    s_vkt.tried = true;
    if (!_sg.vk.dev || !_sg.vk.instance || !_sg.vk.phys_dev || !vkGetInstanceProcAddr)
        return false;
    VkInstance inst = _sg.vk.instance;
    PFN_vkGetPhysicalDeviceQueueFamilyProperties qfp =
        (PFN_vkGetPhysicalDeviceQueueFamilyProperties)vkGetInstanceProcAddr(
            inst, "vkGetPhysicalDeviceQueueFamilyProperties");
    s_vkt.createPool = (PFN_vkCreateQueryPool)vkGetInstanceProcAddr(inst, "vkCreateQueryPool");
    s_vkt.cmdReset = (PFN_vkCmdResetQueryPool)vkGetInstanceProcAddr(inst, "vkCmdResetQueryPool");
    s_vkt.cmdTimestamp =
        (PFN_vkCmdWriteTimestamp)vkGetInstanceProcAddr(inst, "vkCmdWriteTimestamp");
    s_vkt.getResults =
        (PFN_vkGetQueryPoolResults)vkGetInstanceProcAddr(inst, "vkGetQueryPoolResults");
    if (!qfp || !s_vkt.createPool || !s_vkt.cmdReset || !s_vkt.cmdTimestamp ||
        !s_vkt.getResults)
        return false;

    VkPhysicalDeviceProperties2 props;
    memset(&props, 0, sizeof(props));
    props.sType = VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_PROPERTIES_2;
    vkGetPhysicalDeviceProperties2(_sg.vk.phys_dev, &props);
    if (props.properties.limits.timestampPeriod <= 0.0f) return false;
    s_vkt.periodNs = props.properties.limits.timestampPeriod;

    VkQueueFamilyProperties fams[32];
    uint32_t n = 0;
    qfp(_sg.vk.phys_dev, &n, NULL);
    if (n == 0 || n > 32) return false;
    qfp(_sg.vk.phys_dev, &n, fams);
    if (_sg.vk.queue_family_index >= n) return false;
    const uint32_t bits = fams[_sg.vk.queue_family_index].timestampValidBits;
    if (bits == 0) return false;
    s_vkt.mask = bits >= 64 ? ~(uint64_t)0 : (((uint64_t)1 << bits) - 1);

    VkQueryPoolCreateInfo ci;
    memset(&ci, 0, sizeof(ci));
    ci.sType = VK_STRUCTURE_TYPE_QUERY_POOL_CREATE_INFO;
    ci.queryType = VK_QUERY_TYPE_TIMESTAMP;
    ci.queryCount = 2 * SPYDER_VKT_SLOTS;
    if (s_vkt.createPool(_sg.vk.dev, &ci, NULL, &s_vkt.pool) != VK_SUCCESS) return false;
    s_vkt.ok = true;
    return true;
}

__attribute__((visibility("default")))
void spyder_vk_gpu_timer_begin(void) {
    if (s_vkt.cur >= 0 || !spyder_vkt_init()) return;
    // Called just before the frame's first sg_begin_pass, which would
    // acquire the frame's command buffers itself; acquiring them here first
    // (idempotent) lets the stamp go in ahead of vkCmdBeginRendering.
    _sg_vk_acquire_frame_command_buffers();
    if (!_sg.vk.frame.cmd_buf || !_sg.vk.frame.stream_cmd_buf) return;
    const int slot = (int)(s_vkt.next % SPYDER_VKT_SLOTS);
    if (s_vkt.state[slot] != 0) return;  // ring full: skip this frame
    s_vkt.cmdReset(_sg.vk.frame.stream_cmd_buf, s_vkt.pool, (uint32_t)slot * 2, 2);
    s_vkt.cmdTimestamp(_sg.vk.frame.cmd_buf, VK_PIPELINE_STAGE_COLOR_ATTACHMENT_OUTPUT_BIT,
                       s_vkt.pool, (uint32_t)slot * 2);
    s_vkt.state[slot] = 1;
    s_vkt.cur = slot;
}

__attribute__((visibility("default")))
void spyder_vk_gpu_timer_end(void) {
    if (s_vkt.cur < 0) return;
    const int slot = s_vkt.cur;
    s_vkt.cur = -1;
    if (!_sg.vk.frame.cmd_buf) {
        s_vkt.state[slot] = 0;
        return;
    }
    s_vkt.cmdTimestamp(_sg.vk.frame.cmd_buf, VK_PIPELINE_STAGE_BOTTOM_OF_PIPE_BIT, s_vkt.pool,
                       (uint32_t)slot * 2 + 1);
    s_vkt.state[slot] = 2;
    s_vkt.next++;
}

// A frame that committed without reaching end (replay failed mid-frame):
// its TOP timestamp went out without a BOTTOM; free the slot (the next use
// resets it first).
__attribute__((visibility("default")))
void spyder_vk_gpu_timer_abandon(void) {
    if (s_vkt.cur >= 0) {
        s_vkt.state[s_vkt.cur] = 0;
        s_vkt.cur = -1;
    }
}

__attribute__((visibility("default")))
int spyder_vk_gpu_timer_poll(double* outMs, int max) {
    if (!s_vkt.ok) return 0;
    int n = 0;
    for (uint32_t k = 0; k < SPYDER_VKT_SLOTS && n < max; ++k) {
        const int slot = (int)((s_vkt.next + k) % SPYDER_VKT_SLOTS);  // oldest first
        if (s_vkt.state[slot] != 2) continue;
        uint64_t ts[2] = {0, 0};
        const VkResult r = s_vkt.getResults(_sg.vk.dev, s_vkt.pool, (uint32_t)slot * 2, 2,
                                            sizeof(ts), ts, sizeof(uint64_t),
                                            VK_QUERY_RESULT_64_BIT);
        if (r != VK_SUCCESS) continue;  // VK_NOT_READY: still in flight
        const uint64_t d = ((ts[1] & s_vkt.mask) - (ts[0] & s_vkt.mask)) & s_vkt.mask;
        outMs[n++] = (double)d * s_vkt.periodNs / 1e6;
        s_vkt.state[slot] = 0;
    }
    return n;
}
