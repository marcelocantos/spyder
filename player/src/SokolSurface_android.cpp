// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Android SokolSurface for the spyder player (🎯T256.3): sokol_gfx on the
// device GPU, Vulkan where the device clears sokol's bar and GLES3 otherwise.
// Adapted from ge's src/SokolContext_android.cpp (🎯T107); spyder copies the
// approach and does not link ge.
//
// Selection happens once, before the window exists, because SDL needs to know
// whether to make a Vulkan or an OpenGL window (SokolSurface::windowFlags):
//
//   1. A forced backend wins: intent extra `render_backend`, system property
//      `debug.spyder.render_backend`, or env SPYDER_RENDER_BACKEND
//      ("gles" / "gles3" / "vulkan").
//   2. Otherwise spyder_vk_probe() decides (instance ≥1.1, device ≥1.3,
//      VK_EXT_descriptor_buffer, descriptorBuffer / bufferDeviceAddress /
//      dynamicRendering / synchronization2, a graphics queue).
//
// If Vulkan bring-up then fails anywhere (instance, surface, device, swapchain,
// sg_setup), the surface replaces the window with an OpenGL one and runs GLES3.
//
// sokol's implementation lives in libspydersokol-vk.so or libspydersokol-gles.so;
// this TU only fills the public sg_environment / sg_swapchain structs and binds
// the chosen backend's sg_* table into libmain's forwarder shim.
//
// Swapchain format matches the macOS / iOS surfaces: BGRA8 colour, no depth.
// Server pipelines that name BGRA8 explicitly then match the swapchain on
// Vulkan; GLES has no BGRA8 render target, so SokolReplay rewrites BGRA8 to
// RGBA8 under GLES.

#include <player/SokolSurface.h>

#include <SDL3/SDL.h>
#include <SDL3/SDL_vulkan.h>
#include <spdlog/spdlog.h>

#include <GLES3/gl3.h>
#include <jni.h>
#include <sys/system_properties.h>
#include <vulkan/vulkan.h>

#include <algorithm>
#include <cctype>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

#include "sokol_gfx.h"
#include "spyder_sokol_dispatch.h"   // spyder_sg_api, spyder_sokol_set_api

#include "SokolVkLoader_android.h"   // spyder_sokol_vk_init_loader
#include "VkProbe_android.h"

extern "C" const spyder_sg_api* spyder_sokol_bind_gles(void);
extern "C" const spyder_sg_api* spyder_sokol_bind_vk(void);

namespace spyder {

namespace {

enum class Backend { Gles3, Vulkan };

void playerSokolLog(const char* tag, uint32_t level, uint32_t item,
                    const char* msg, uint32_t line, const char* file, void*) {
    SPDLOG_LOGGER_CALL(spdlog::default_logger().get(),
        level <= 1 ? spdlog::level::err : spdlog::level::warn,
        "player-sokol[{}] {}({},{}): {}",
        tag ? tag : "?", file ? file : "?", line, item, msg ? msg : "");
}

bool vkOk(VkResult r, const char* what) {
    if (r == VK_SUCCESS) return true;
    SPDLOG_ERROR("SokolSurface: {} failed: VkResult {}", what, int(r));
    return false;
}

const void* vkHandle(VkImage h)     { return reinterpret_cast<const void*>(uintptr_t(h)); }
const void* vkHandle(VkImageView h) { return reinterpret_cast<const void*>(uintptr_t(h)); }
const void* vkHandle(VkSemaphore h) { return reinterpret_cast<const void*>(uintptr_t(h)); }

sg_pixel_format sgFormat(VkFormat f) {
    return f == VK_FORMAT_B8G8R8A8_UNORM ? SG_PIXELFORMAT_BGRA8 : SG_PIXELFORMAT_RGBA8;
}

void fillPoolSizes(sg_desc& d) {
    d.image_pool_size = 2048;
    d.view_pool_size = 4096;
    d.buffer_pool_size = 1024;
    d.shader_pool_size = 256;
    d.pipeline_pool_size = 256;
    d.sampler_pool_size = 256;
}

std::string lower(std::string s) {
    for (auto& c : s) c = char(std::tolower(static_cast<unsigned char>(c)));
    return s;
}

// PlayerActivity.getRenderBackend() — the `render_backend` intent extra.
std::string intentRenderBackend() {
    auto* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
    if (!env) return {};
    jclass cls = env->FindClass("com/spyder/player/PlayerActivity");
    if (!cls) { env->ExceptionClear(); return {}; }
    jmethodID mid = env->GetStaticMethodID(cls, "getRenderBackend", "()Ljava/lang/String;");
    if (!mid) { env->ExceptionClear(); env->DeleteLocalRef(cls); return {}; }
    auto obj = static_cast<jstring>(env->CallStaticObjectMethod(cls, mid));
    env->DeleteLocalRef(cls);
    if (env->ExceptionCheck()) { env->ExceptionClear(); return {}; }
    if (!obj) return {};
    const char* chars = env->GetStringUTFChars(obj, nullptr);
    std::string out = chars ? chars : "";
    if (chars) env->ReleaseStringUTFChars(obj, chars);
    env->DeleteLocalRef(obj);
    return out;
}

// Forced backend request, and where it came from ("" when none).
std::string forcedBackend(std::string& source) {
    if (std::string v = intentRenderBackend(); !v.empty()) {
        source = "intent render_backend";
        return lower(v);
    }
    char prop[PROP_VALUE_MAX] = {};
    if (__system_property_get("debug.spyder.render_backend", prop) > 0 && prop[0]) {
        source = "debug.spyder.render_backend";
        return lower(prop);
    }
    if (const char* e = std::getenv("SPYDER_RENDER_BACKEND"); e && *e) {
        source = "SPYDER_RENDER_BACKEND";
        return lower(e);
    }
    return {};
}

struct Choice {
    Backend backend = Backend::Gles3;
    std::string why;
    // render_backend=vulkan-fail: take the Vulkan path, then fail its bring-up
    // once the device and swapchain exist, so the GLES3 fallback (and the
    // Vulkan teardown before it) can be exercised on a device that passes the
    // probe.
    bool simulateBringupFailure = false;
};

// Decided once per process, before the first window is created.
Choice& choice() {
    static Choice c = [] {
        Choice out;
        std::string source;
        const std::string forced = forcedBackend(source);
        if (forced == "gles" || forced == "gles3") {
            out.backend = Backend::Gles3;
            out.why = "forced by " + source;
            return out;
        }
        spyder_vk_result probe{};
        const bool accept = spyder_vk_probe(&probe) == SPYDER_VK_ACCEPT;
        char ver[32];
        std::snprintf(ver, sizeof ver, "%u.%u.%u",
                      VK_API_VERSION_MAJOR(probe.device_api_version),
                      VK_API_VERSION_MINOR(probe.device_api_version),
                      VK_API_VERSION_PATCH(probe.device_api_version));
        if (forced == "vulkan-fail") {
            out.backend = Backend::Vulkan;
            out.simulateBringupFailure = true;
            out.why = "forced by " + source + ", bring-up failure simulated (probe " +
                      (accept ? "ACCEPT" : std::string("REJECT: ") + probe.reject_reasons) + ")";
            return out;
        }
        if (forced == "vulkan" || forced == "vk") {
            out.backend = Backend::Vulkan;
            out.why = "forced by " + source + " (probe " +
                      (accept ? "ACCEPT" : std::string("REJECT: ") + probe.reject_reasons) + ")";
            return out;
        }
        if (!forced.empty()) {
            SPDLOG_WARN("SokolSurface: ignoring unknown {}='{}' (want gles|vulkan|vulkan-fail)",
                        source, forced);
        }
        if (accept) {
            out.backend = Backend::Vulkan;
            out.why = std::string("vk probe ACCEPT device=\"") + probe.device_name +
                      "\" api=" + ver;
        } else {
            out.backend = Backend::Gles3;
            out.why = std::string("vk probe REJECT device=\"") + probe.device_name +
                      "\" api=" + ver + " reasons=[" + probe.reject_reasons + "]";
        }
        return out;
    }();
    return c;
}

void setGlAttributes() {
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_PROFILE_MASK, SDL_GL_CONTEXT_PROFILE_ES);
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_MAJOR_VERSION, 3);
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_MINOR_VERSION, 0);
    SDL_GL_SetAttribute(SDL_GL_DOUBLEBUFFER, 1);
    SDL_GL_SetAttribute(SDL_GL_DEPTH_SIZE, 0);
    SDL_GL_SetAttribute(SDL_GL_RED_SIZE, 8);
    SDL_GL_SetAttribute(SDL_GL_GREEN_SIZE, 8);
    SDL_GL_SetAttribute(SDL_GL_BLUE_SIZE, 8);
    SDL_GL_SetAttribute(SDL_GL_ALPHA_SIZE, 8);
}

} // namespace

// ── abstract backend ────────────────────────────────────────────────
struct SokolSurface::Impl {
    SDL_Window* window = nullptr;
    CaptureSink captureSink;
    int width = 0;
    int height = 0;
    bool ok = false;
    bool paused = false;

    virtual ~Impl() = default;
    virtual bool init() = 0;
    virtual bool acquire(sg_swapchain& sc) = 0;
    virtual void present(bool rendered) = 0;
    virtual void background() { paused = true; }
    virtual void foreground() = 0;
    virtual const char* name() const = 0;

    void syncSize() {
        int pxW = 0, pxH = 0;
        if (window && SDL_GetWindowSizeInPixels(window, &pxW, &pxH) && pxW > 0 && pxH > 0) {
            width = pxW;
            height = pxH;
        }
    }
};

namespace {

// ── GLES3 ───────────────────────────────────────────────────────────
struct GlesImpl final : SokolSurface::Impl {
    SDL_GLContext gl = nullptr;

    const char* name() const override { return "GLES3"; }

    bool init() override {
        gl = SDL_GL_CreateContext(window);
        if (!gl) {
            SPDLOG_ERROR("SokolSurface: SDL_GL_CreateContext failed: {}", SDL_GetError());
            return false;
        }
        if (!SDL_GL_MakeCurrent(window, gl)) {
            SPDLOG_ERROR("SokolSurface: SDL_GL_MakeCurrent failed: {}", SDL_GetError());
            return false;
        }
        SDL_GL_SetSwapInterval(1);
        syncSize();

        sg_desc desc{};
        desc.environment.defaults.color_format = SG_PIXELFORMAT_RGBA8;
        desc.environment.defaults.depth_format = SG_PIXELFORMAT_NONE;
        desc.environment.defaults.sample_count = 1;
        desc.logger.func = playerSokolLog;
        fillPoolSizes(desc);
        spyder_sokol_set_api(spyder_sokol_bind_gles());
        sg_setup(&desc);
        if (!sg_isvalid()) {
            SPDLOG_ERROR("SokolSurface: sg_setup (GLES3) failed");
            return false;
        }
        SPDLOG_INFO("SokolSurface: {}x{} GLES3 renderer=\"{}\" version=\"{}\"",
                    width, height,
                    reinterpret_cast<const char*>(glGetString(GL_RENDERER)),
                    reinterpret_cast<const char*>(glGetString(GL_VERSION)));
        return true;
    }

    ~GlesImpl() override {
        if (gl) {
            SDL_GL_MakeCurrent(window, gl);
            if (sg_isvalid()) sg_shutdown();
            SDL_GL_DestroyContext(gl);
        }
    }

    bool acquire(sg_swapchain& sc) override {
        if (paused || !sg_isvalid()) return false;
        syncSize();
        if (width <= 0 || height <= 0) return false;
        sc = {};
        sc.width = width;
        sc.height = height;
        sc.sample_count = 1;
        sc.color_format = SG_PIXELFORMAT_RGBA8;
        sc.depth_format = SG_PIXELFORMAT_NONE;
        sc.gl.framebuffer = 0;  // default EGL window framebuffer
        return true;
    }

    void present(bool rendered) override {
        if (!rendered) {
            captureSink = nullptr;
            return;  // nothing new in the back buffer; keep showing the last frame
        }
        if (captureSink) {
            // glReadPixels is bottom-up; flip to top-down RGBA8.
            auto sink = std::move(captureSink);
            captureSink = nullptr;
            const int w = width, h = height;
            if (w > 0 && h > 0) {
                const size_t row = size_t(w) * 4;
                std::vector<uint8_t> raw(row * h), rgba(row * h);
                glReadPixels(0, 0, w, h, GL_RGBA, GL_UNSIGNED_BYTE, raw.data());
                for (int y = 0; y < h; ++y) {
                    std::memcpy(&rgba[size_t(h - 1 - y) * row], &raw[size_t(y) * row], row);
                }
                sink(rgba.data(), w, h);
            }
        }
        SDL_GL_SwapWindow(window);
    }

    void foreground() override {
        if (window && gl && !SDL_GL_MakeCurrent(window, gl)) {
            SPDLOG_WARN("SokolSurface: SDL_GL_MakeCurrent on foreground failed: {}",
                        SDL_GetError());
        }
        syncSize();
        paused = false;
    }
};

// ── Vulkan ──────────────────────────────────────────────────────────
struct VkImpl final : SokolSurface::Impl {
    VkInstance instance = VK_NULL_HANDLE;
    VkSurfaceKHR surface = VK_NULL_HANDLE;
    VkPhysicalDevice physicalDevice = VK_NULL_HANDLE;
    VkDevice device = VK_NULL_HANDLE;
    VkQueue queue = VK_NULL_HANDLE;
    uint32_t queueFamily = 0;

    VkSwapchainKHR swapchain = VK_NULL_HANDLE;
    VkFormat swapchainFormat = VK_FORMAT_B8G8R8A8_UNORM;
    VkColorSpaceKHR colorSpace = VK_COLOR_SPACE_SRGB_NONLINEAR_KHR;
    VkExtent2D extent{};
    std::vector<VkImage> images;
    std::vector<VkImageView> views;

    struct Sync {
        VkSemaphore presentComplete = VK_NULL_HANDLE;
        VkSemaphore renderFinished = VK_NULL_HANDLE;
    };
    std::vector<Sync> sync;
    uint32_t frameIndex = 0;
    uint32_t imageIndex = 0;
    // An image is acquired and not yet presented. A frame whose replay drew
    // nothing keeps it for the next acquire: presenting it would wait on a
    // render-finished semaphore nobody signalled.
    bool imageHeld = false;
    bool surfaceLost = false;
    std::string deviceName;

    const char* name() const override { return "Vulkan"; }

    bool init() override {
        if (!createInstance()) return false;
        if (!spyder_sokol_vk_init_loader(instance)) {
            SPDLOG_ERROR("SokolSurface: Vulkan loader for sokol could not resolve its entry points");
            return false;
        }
        if (!SDL_Vulkan_CreateSurface(window, instance, nullptr, &surface)) {
            SPDLOG_ERROR("SokolSurface: SDL_Vulkan_CreateSurface failed: {}", SDL_GetError());
            return false;
        }
        if (!chooseDevice() || !createDevice() || !createSwapchain()) return false;
        if (choice().simulateBringupFailure) {
            SPDLOG_ERROR("SokolSurface: simulated Vulkan bring-up failure after swapchain "
                         "(render_backend=vulkan-fail)");
            return false;
        }

        sg_desc desc{};
        desc.environment.defaults.color_format = sgFormat(swapchainFormat);
        desc.environment.defaults.depth_format = SG_PIXELFORMAT_NONE;
        desc.environment.defaults.sample_count = 1;
        desc.environment.vulkan.instance = instance;
        desc.environment.vulkan.physical_device = physicalDevice;
        desc.environment.vulkan.device = device;
        desc.environment.vulkan.queue = queue;
        desc.environment.vulkan.queue_family_index = queueFamily;
        desc.logger.func = playerSokolLog;
        fillPoolSizes(desc);
        spyder_sokol_set_api(spyder_sokol_bind_vk());
        sg_setup(&desc);
        if (!sg_isvalid()) {
            SPDLOG_ERROR("SokolSurface: sg_setup (Vulkan) failed");
            return false;
        }
        SPDLOG_INFO("SokolSurface: {}x{} Vulkan device=\"{}\" swapchain format={}",
                    width, height, deviceName,
                    swapchainFormat == VK_FORMAT_B8G8R8A8_UNORM ? "BGRA8" : "RGBA8");
        return true;
    }

    ~VkImpl() override {
        if (device) vkDeviceWaitIdle(device);
        if (sg_isvalid()) sg_shutdown();
        // An sg_setup that failed half-way still holds the bound table; drop it
        // so a GLES fallback starts clean.
        spyder_sokol_set_api(nullptr);
        destroySwapchain();
        if (device) vkDestroyDevice(device, nullptr);
        if (surface) vkDestroySurfaceKHR(instance, surface, nullptr);
        if (instance) vkDestroyInstance(instance, nullptr);
    }

    bool createInstance() {
        Uint32 sdlCount = 0;
        const char* const* sdlExts = SDL_Vulkan_GetInstanceExtensions(&sdlCount);
        if (!sdlExts || sdlCount == 0) {
            SPDLOG_ERROR("SokolSurface: SDL_Vulkan_GetInstanceExtensions failed: {}",
                         SDL_GetError());
            return false;
        }
        std::vector<const char*> exts(sdlExts, sdlExts + sdlCount);
        // sokol's debug build names every object via vkSetDebugUtilsObjectNameEXT
        // and asserts the pointer; strict loaders (Adreno) only return it when
        // the extension is enabled.
        uint32_t n = 0;
        vkEnumerateInstanceExtensionProperties(nullptr, &n, nullptr);
        std::vector<VkExtensionProperties> props(n);
        vkEnumerateInstanceExtensionProperties(nullptr, &n, props.data());
        for (const auto& p : props) {
            if (std::strcmp(p.extensionName, VK_EXT_DEBUG_UTILS_EXTENSION_NAME) == 0) {
                exts.push_back(VK_EXT_DEBUG_UTILS_EXTENSION_NAME);
                break;
            }
        }
        VkApplicationInfo app{VK_STRUCTURE_TYPE_APPLICATION_INFO};
        app.pApplicationName = "spyder-player";
        app.pEngineName = "spyder-player";
        app.apiVersion = VK_API_VERSION_1_3;
        VkInstanceCreateInfo ci{VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO};
        ci.pApplicationInfo = &app;
        ci.enabledExtensionCount = uint32_t(exts.size());
        ci.ppEnabledExtensionNames = exts.data();
        return vkOk(vkCreateInstance(&ci, nullptr, &instance), "vkCreateInstance");
    }

    bool chooseDevice() {
        uint32_t count = 0;
        if (!vkOk(vkEnumeratePhysicalDevices(instance, &count, nullptr),
                  "vkEnumeratePhysicalDevices") || count == 0) {
            return false;
        }
        std::vector<VkPhysicalDevice> devs(count);
        vkEnumeratePhysicalDevices(instance, &count, devs.data());
        for (VkPhysicalDevice pd : devs) {
            uint32_t qn = 0;
            vkGetPhysicalDeviceQueueFamilyProperties(pd, &qn, nullptr);
            std::vector<VkQueueFamilyProperties> qs(qn);
            vkGetPhysicalDeviceQueueFamilyProperties(pd, &qn, qs.data());
            for (uint32_t i = 0; i < qn; ++i) {
                VkBool32 present = VK_FALSE;
                vkGetPhysicalDeviceSurfaceSupportKHR(pd, i, surface, &present);
                if ((qs[i].queueFlags & VK_QUEUE_GRAPHICS_BIT) && present) {
                    physicalDevice = pd;
                    queueFamily = i;
                    VkPhysicalDeviceProperties props;
                    vkGetPhysicalDeviceProperties(pd, &props);
                    deviceName = props.deviceName;
                    return true;
                }
            }
        }
        SPDLOG_ERROR("SokolSurface: no Vulkan graphics+present queue family");
        return false;
    }

    bool createDevice() {
        float priority = 1.0f;
        VkDeviceQueueCreateInfo qci{VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO};
        qci.queueFamilyIndex = queueFamily;
        qci.queueCount = 1;
        qci.pQueuePriorities = &priority;

        const char* extensions[] = {
            VK_KHR_SWAPCHAIN_EXTENSION_NAME,
            VK_EXT_DESCRIPTOR_BUFFER_EXTENSION_NAME,
        };
        VkPhysicalDeviceDescriptorBufferFeaturesEXT descriptorBuffer{
            VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_DESCRIPTOR_BUFFER_FEATURES_EXT};
        descriptorBuffer.descriptorBuffer = VK_TRUE;
        VkPhysicalDeviceBufferDeviceAddressFeatures bda{
            VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_BUFFER_DEVICE_ADDRESS_FEATURES};
        bda.pNext = &descriptorBuffer;
        bda.bufferDeviceAddress = VK_TRUE;
        VkPhysicalDeviceSynchronization2Features sync2{
            VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_SYNCHRONIZATION_2_FEATURES};
        sync2.pNext = &bda;
        sync2.synchronization2 = VK_TRUE;
        VkPhysicalDeviceDynamicRenderingFeatures dyn{
            VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_DYNAMIC_RENDERING_FEATURES};
        dyn.pNext = &sync2;
        dyn.dynamicRendering = VK_TRUE;

        VkDeviceCreateInfo ci{VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO};
        ci.pNext = &dyn;
        ci.queueCreateInfoCount = 1;
        ci.pQueueCreateInfos = &qci;
        ci.enabledExtensionCount = uint32_t(sizeof extensions / sizeof extensions[0]);
        ci.ppEnabledExtensionNames = extensions;
        if (!vkOk(vkCreateDevice(physicalDevice, &ci, nullptr, &device), "vkCreateDevice")) {
            return false;
        }
        vkGetDeviceQueue(device, queueFamily, 0, &queue);
        return queue != VK_NULL_HANDLE;
    }

    void destroySwapchain() {
        for (auto& s : sync) {
            if (s.presentComplete) vkDestroySemaphore(device, s.presentComplete, nullptr);
            if (s.renderFinished) vkDestroySemaphore(device, s.renderFinished, nullptr);
        }
        sync.clear();
        for (VkImageView v : views) {
            if (v) vkDestroyImageView(device, v, nullptr);
        }
        views.clear();
        images.clear();
        if (swapchain) vkDestroySwapchainKHR(device, swapchain, nullptr);
        swapchain = VK_NULL_HANDLE;
        imageHeld = false;
    }

    bool createSwapchain() {
        if (device) vkDeviceWaitIdle(device);
        destroySwapchain();
        syncSize();

        VkSurfaceCapabilitiesKHR caps{};
        if (!vkOk(vkGetPhysicalDeviceSurfaceCapabilitiesKHR(physicalDevice, surface, &caps),
                  "vkGetPhysicalDeviceSurfaceCapabilitiesKHR")) {
            return false;
        }
        uint32_t fn = 0;
        vkGetPhysicalDeviceSurfaceFormatsKHR(physicalDevice, surface, &fn, nullptr);
        std::vector<VkSurfaceFormatKHR> formats(fn);
        vkGetPhysicalDeviceSurfaceFormatsKHR(physicalDevice, surface, &fn, formats.data());
        // BGRA8 to match the Metal surfaces; RGBA8 when the surface lacks it.
        const VkSurfaceFormatKHR* pick = nullptr;
        for (VkFormat want : {VK_FORMAT_B8G8R8A8_UNORM, VK_FORMAT_R8G8B8A8_UNORM}) {
            for (const auto& f : formats) {
                if (f.format == want) { pick = &f; break; }
            }
            if (pick) break;
        }
        if (!pick) {
            SPDLOG_ERROR("SokolSurface: surface offers neither BGRA8 nor RGBA8 UNORM");
            return false;
        }
        swapchainFormat = pick->format;
        colorSpace = pick->colorSpace;

        // Prefer the SDL window size. currentExtent can stay panel-native
        // (portrait) while the activity is landscape; trust it only when it has
        // the window's aspect class.
        const bool winLandscape = width >= height;
        const bool extLandscape = caps.currentExtent.width >= caps.currentExtent.height;
        if (caps.currentExtent.width != UINT32_MAX && caps.currentExtent.width > 0 &&
            caps.currentExtent.height > 0 && winLandscape == extLandscape) {
            extent = caps.currentExtent;
        } else {
            extent.width = std::clamp<uint32_t>(uint32_t(std::max(1, width)),
                                                caps.minImageExtent.width,
                                                caps.maxImageExtent.width);
            extent.height = std::clamp<uint32_t>(uint32_t(std::max(1, height)),
                                                 caps.minImageExtent.height,
                                                 caps.maxImageExtent.height);
        }
        width = int(extent.width);
        height = int(extent.height);

        uint32_t imageCount = std::max(2u, caps.minImageCount + 1);
        if (caps.maxImageCount > 0) imageCount = std::min(imageCount, caps.maxImageCount);

        VkSwapchainCreateInfoKHR ci{VK_STRUCTURE_TYPE_SWAPCHAIN_CREATE_INFO_KHR};
        ci.surface = surface;
        ci.minImageCount = imageCount;
        ci.imageFormat = swapchainFormat;
        ci.imageColorSpace = colorSpace;
        ci.imageExtent = extent;
        ci.imageArrayLayers = 1;
        ci.imageUsage = VK_IMAGE_USAGE_COLOR_ATTACHMENT_BIT;
        if (caps.supportedUsageFlags & VK_IMAGE_USAGE_TRANSFER_SRC_BIT) {
            ci.imageUsage |= VK_IMAGE_USAGE_TRANSFER_SRC_BIT;  // parity-oracle readback
        }
        ci.imageSharingMode = VK_SHARING_MODE_EXCLUSIVE;
        // IDENTITY preTransform: matching currentTransform (ROTATE_90 on a
        // portrait-native panel in landscape) without an app-side prerotation
        // makes the compositor show the frame on its side. The cost is a
        // compositor blit. See ge docs/android-renderer-backend.md.
        ci.preTransform = (caps.supportedTransforms & VK_SURFACE_TRANSFORM_IDENTITY_BIT_KHR)
            ? VK_SURFACE_TRANSFORM_IDENTITY_BIT_KHR : caps.currentTransform;
        ci.compositeAlpha = VK_COMPOSITE_ALPHA_OPAQUE_BIT_KHR;
        ci.presentMode = VK_PRESENT_MODE_FIFO_KHR;
        ci.clipped = VK_TRUE;
        if (!vkOk(vkCreateSwapchainKHR(device, &ci, nullptr, &swapchain),
                  "vkCreateSwapchainKHR")) {
            return false;
        }

        uint32_t count = 0;
        vkGetSwapchainImagesKHR(device, swapchain, &count, nullptr);
        images.resize(count);
        vkGetSwapchainImagesKHR(device, swapchain, &count, images.data());
        views.resize(count, VK_NULL_HANDLE);
        for (uint32_t i = 0; i < count; ++i) {
            VkImageViewCreateInfo vi{VK_STRUCTURE_TYPE_IMAGE_VIEW_CREATE_INFO};
            vi.image = images[i];
            vi.viewType = VK_IMAGE_VIEW_TYPE_2D;
            vi.format = swapchainFormat;
            vi.subresourceRange.aspectMask = VK_IMAGE_ASPECT_COLOR_BIT;
            vi.subresourceRange.levelCount = 1;
            vi.subresourceRange.layerCount = 1;
            if (!vkOk(vkCreateImageView(device, &vi, nullptr, &views[i]), "vkCreateImageView")) {
                return false;
            }
        }
        sync.resize(std::max<size_t>(2, count));
        VkSemaphoreCreateInfo si{VK_STRUCTURE_TYPE_SEMAPHORE_CREATE_INFO};
        for (auto& s : sync) {
            if (!vkOk(vkCreateSemaphore(device, &si, nullptr, &s.presentComplete), "vkCreateSemaphore") ||
                !vkOk(vkCreateSemaphore(device, &si, nullptr, &s.renderFinished), "vkCreateSemaphore")) {
                return false;
            }
        }
        frameIndex = 0;
        SPDLOG_INFO("SokolSurface: Vulkan swapchain {}x{}, {} images", width, height, count);
        return true;
    }

    // Android destroys the native window behind a VkSurfaceKHR when the app is
    // backgrounded; the old surface answers SURFACE_LOST for ever. Make a new
    // one from SDL's current window (only once SDL reports it restored).
    bool rebuildSurface() {
        if (device) vkDeviceWaitIdle(device);
        destroySwapchain();
        if (surface) vkDestroySurfaceKHR(instance, surface, nullptr);
        surface = VK_NULL_HANDLE;
        if (!SDL_Vulkan_CreateSurface(window, instance, nullptr, &surface)) {
            SPDLOG_ERROR("SokolSurface: SDL_Vulkan_CreateSurface after surface loss failed: {}",
                         SDL_GetError());
            surface = VK_NULL_HANDLE;
            return false;
        }
        return createSwapchain();
    }

    bool acquire(sg_swapchain& sc) override {
        if (paused || surfaceLost || !sg_isvalid() || sync.empty()) return false;
        if (!imageHeld) {
            int pxW = 0, pxH = 0;
            if (SDL_GetWindowSizeInPixels(window, &pxW, &pxH) && pxW > 0 && pxH > 0 &&
                (pxW != width || pxH != height)) {
                if (!createSwapchain()) return false;
            }
            auto& s = sync[frameIndex % sync.size()];
            const VkResult r = vkAcquireNextImageKHR(device, swapchain, UINT64_MAX,
                                                     s.presentComplete, VK_NULL_HANDLE,
                                                     &imageIndex);
            if (r == VK_ERROR_OUT_OF_DATE_KHR) {
                createSwapchain();
                return false;
            }
            if (r == VK_ERROR_SURFACE_LOST_KHR) {
                SPDLOG_INFO("SokolSurface: Vulkan surface lost on acquire");
                surfaceLost = true;
                return false;
            }
            if (r != VK_SUCCESS && r != VK_SUBOPTIMAL_KHR) {
                SPDLOG_ERROR("SokolSurface: vkAcquireNextImageKHR failed: VkResult {}", int(r));
                return false;
            }
            imageHeld = true;
        }
        const auto& s = sync[frameIndex % sync.size()];
        sc = {};
        sc.width = width;
        sc.height = height;
        sc.sample_count = 1;
        sc.color_format = sgFormat(swapchainFormat);
        sc.depth_format = SG_PIXELFORMAT_NONE;
        sc.vulkan.render_image = vkHandle(images[imageIndex]);
        sc.vulkan.render_view = vkHandle(views[imageIndex]);
        sc.vulkan.render_finished_semaphore = vkHandle(s.renderFinished);
        sc.vulkan.present_complete_semaphore = vkHandle(s.presentComplete);
        return true;
    }

    void present(bool rendered) override {
        if (!imageHeld) return;
        if (!rendered) {
            captureSink = nullptr;
            return;  // keep the image for the next acquire
        }
        imageHeld = false;
        if (captureSink) {
            auto sink = std::move(captureSink);
            captureSink = nullptr;
            vkQueueWaitIdle(queue);  // rendered and in PRESENT_SRC before copy
            captureSwapchain(sink);
        }
        auto& s = sync[frameIndex % sync.size()];
        VkPresentInfoKHR pi{VK_STRUCTURE_TYPE_PRESENT_INFO_KHR};
        pi.waitSemaphoreCount = 1;
        pi.pWaitSemaphores = &s.renderFinished;
        pi.swapchainCount = 1;
        pi.pSwapchains = &swapchain;
        pi.pImageIndices = &imageIndex;
        const VkResult r = vkQueuePresentKHR(queue, &pi);
        // SUBOPTIMAL is expected with IDENTITY preTransform on a rotated panel;
        // recreating on it would livelock.
        if (r == VK_ERROR_OUT_OF_DATE_KHR) {
            createSwapchain();
        } else if (r == VK_ERROR_SURFACE_LOST_KHR) {
            SPDLOG_INFO("SokolSurface: Vulkan surface lost on present");
            surfaceLost = true;
        } else if (r != VK_SUCCESS && r != VK_SUBOPTIMAL_KHR) {
            SPDLOG_ERROR("SokolSurface: vkQueuePresentKHR failed: VkResult {}", int(r));
        }
        frameIndex = (frameIndex + 1) % uint32_t(std::max<size_t>(1, sync.size()));
    }

    // Copy the just-rendered swapchain image into the sink as top-down RGBA8.
    // Dev-only one-shot (parity oracle), so it builds and frees its staging
    // resources per call.
    void captureSwapchain(const SokolSurface::CaptureSink& sink) {
        if (width <= 0 || height <= 0 || imageIndex >= images.size()) return;
        const VkDeviceSize size = VkDeviceSize(width) * height * 4;
        VkBuffer buf = VK_NULL_HANDLE;
        VkDeviceMemory mem = VK_NULL_HANDLE;
        VkBufferCreateInfo bci{VK_STRUCTURE_TYPE_BUFFER_CREATE_INFO};
        bci.size = size;
        bci.usage = VK_BUFFER_USAGE_TRANSFER_DST_BIT;
        bci.sharingMode = VK_SHARING_MODE_EXCLUSIVE;
        if (!vkOk(vkCreateBuffer(device, &bci, nullptr, &buf), "vkCreateBuffer(capture)")) return;
        VkMemoryRequirements mr;
        vkGetBufferMemoryRequirements(device, buf, &mr);
        VkPhysicalDeviceMemoryProperties mp;
        vkGetPhysicalDeviceMemoryProperties(physicalDevice, &mp);
        const VkMemoryPropertyFlags want =
            VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT | VK_MEMORY_PROPERTY_HOST_COHERENT_BIT;
        uint32_t mt = UINT32_MAX;
        for (uint32_t i = 0; i < mp.memoryTypeCount; ++i) {
            if ((mr.memoryTypeBits & (1u << i)) &&
                (mp.memoryTypes[i].propertyFlags & want) == want) {
                mt = i;
                break;
            }
        }
        VkMemoryAllocateInfo mai{VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO};
        mai.allocationSize = mr.size;
        mai.memoryTypeIndex = mt;
        if (mt == UINT32_MAX ||
            !vkOk(vkAllocateMemory(device, &mai, nullptr, &mem), "vkAllocateMemory(capture)")) {
            vkDestroyBuffer(device, buf, nullptr);
            return;
        }
        vkBindBufferMemory(device, buf, mem, 0);

        VkCommandPool pool = VK_NULL_HANDLE;
        VkCommandPoolCreateInfo pci{VK_STRUCTURE_TYPE_COMMAND_POOL_CREATE_INFO};
        pci.queueFamilyIndex = queueFamily;
        pci.flags = VK_COMMAND_POOL_CREATE_TRANSIENT_BIT;
        vkCreateCommandPool(device, &pci, nullptr, &pool);
        VkCommandBuffer cb = VK_NULL_HANDLE;
        VkCommandBufferAllocateInfo cbai{VK_STRUCTURE_TYPE_COMMAND_BUFFER_ALLOCATE_INFO};
        cbai.commandPool = pool;
        cbai.level = VK_COMMAND_BUFFER_LEVEL_PRIMARY;
        cbai.commandBufferCount = 1;
        vkAllocateCommandBuffers(device, &cbai, &cb);
        VkCommandBufferBeginInfo cbbi{VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO};
        cbbi.flags = VK_COMMAND_BUFFER_USAGE_ONE_TIME_SUBMIT_BIT;
        vkBeginCommandBuffer(cb, &cbbi);

        const VkImage img = images[imageIndex];
        auto barrier = [&](VkImageLayout from, VkImageLayout to, VkAccessFlags srcA,
                           VkAccessFlags dstA, VkPipelineStageFlags srcS,
                           VkPipelineStageFlags dstS) {
            VkImageMemoryBarrier b{VK_STRUCTURE_TYPE_IMAGE_MEMORY_BARRIER};
            b.oldLayout = from;
            b.newLayout = to;
            b.srcQueueFamilyIndex = b.dstQueueFamilyIndex = VK_QUEUE_FAMILY_IGNORED;
            b.image = img;
            b.subresourceRange = {VK_IMAGE_ASPECT_COLOR_BIT, 0, 1, 0, 1};
            b.srcAccessMask = srcA;
            b.dstAccessMask = dstA;
            vkCmdPipelineBarrier(cb, srcS, dstS, 0, 0, nullptr, 0, nullptr, 1, &b);
        };
        barrier(VK_IMAGE_LAYOUT_PRESENT_SRC_KHR, VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL,
                0, VK_ACCESS_TRANSFER_READ_BIT,
                VK_PIPELINE_STAGE_TOP_OF_PIPE_BIT, VK_PIPELINE_STAGE_TRANSFER_BIT);
        VkBufferImageCopy region{};
        region.imageSubresource = {VK_IMAGE_ASPECT_COLOR_BIT, 0, 0, 1};
        region.imageExtent = {uint32_t(width), uint32_t(height), 1};
        vkCmdCopyImageToBuffer(cb, img, VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL, buf, 1, &region);
        barrier(VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL, VK_IMAGE_LAYOUT_PRESENT_SRC_KHR,
                VK_ACCESS_TRANSFER_READ_BIT, 0,
                VK_PIPELINE_STAGE_TRANSFER_BIT, VK_PIPELINE_STAGE_BOTTOM_OF_PIPE_BIT);
        vkEndCommandBuffer(cb);

        VkFence fence = VK_NULL_HANDLE;
        VkFenceCreateInfo fci{VK_STRUCTURE_TYPE_FENCE_CREATE_INFO};
        vkCreateFence(device, &fci, nullptr, &fence);
        VkSubmitInfo si{VK_STRUCTURE_TYPE_SUBMIT_INFO};
        si.commandBufferCount = 1;
        si.pCommandBuffers = &cb;
        vkQueueSubmit(queue, 1, &si, fence);
        vkWaitForFences(device, 1, &fence, VK_TRUE, UINT64_MAX);

        void* mapped = nullptr;
        if (vkMapMemory(device, mem, 0, size, 0, &mapped) == VK_SUCCESS && mapped) {
            const auto* src = static_cast<const uint8_t*>(mapped);
            if (swapchainFormat == VK_FORMAT_B8G8R8A8_UNORM) {
                std::vector<uint8_t> rgba(static_cast<size_t>(size));
                for (size_t i = 0; i + 3 < rgba.size(); i += 4) {
                    rgba[i + 0] = src[i + 2];
                    rgba[i + 1] = src[i + 1];
                    rgba[i + 2] = src[i + 0];
                    rgba[i + 3] = src[i + 3];
                }
                sink(rgba.data(), width, height);
            } else {
                sink(src, width, height);
            }
            vkUnmapMemory(device, mem);
        }
        vkDestroyFence(device, fence, nullptr);
        vkDestroyCommandPool(device, pool, nullptr);
        vkFreeMemory(device, mem, nullptr);
        vkDestroyBuffer(device, buf, nullptr);
    }

    void background() override {
        paused = true;
        if (device) vkDeviceWaitIdle(device);
    }

    void foreground() override {
        syncSize();
        if (device) surfaceLost = !rebuildSurface();
        paused = false;
    }
};

} // namespace

// ── SokolSurface: probe → select → delegate ─────────────────────────
uint64_t SokolSurface::windowFlags() {
    if (choice().backend == Backend::Vulkan) return SDL_WINDOW_VULKAN;
    setGlAttributes();
    return SDL_WINDOW_OPENGL;
}

SokolSurface::SokolSurface(SDL_Window* window) {
    if (!window) {
        m_ = std::make_unique<GlesImpl>();
        return;
    }
    const Choice& c = choice();
    if (c.backend == Backend::Vulkan) {
        SPDLOG_INFO("SokolSurface: backend=Vulkan ({})", c.why);
        auto vk = std::make_unique<VkImpl>();
        vk->window = window;
        if (vk->init()) {
            m_ = std::move(vk);
            m_->ok = true;
            return;
        }
        vk.reset();
        SPDLOG_WARN("SokolSurface: Vulkan bring-up failed — recreating the window for GLES3");
        // SDL picked a Vulkan window; GLES needs an OpenGL one.
        const std::string title = SDL_GetWindowTitle(window);
        int w = 0, h = 0;
        SDL_GetWindowSize(window, &w, &h);
        const SDL_WindowFlags flags =
            (SDL_GetWindowFlags(window) & ~SDL_WINDOW_VULKAN) | SDL_WINDOW_OPENGL;
        SDL_DestroyWindow(window);
        setGlAttributes();
        window = SDL_CreateWindow(title.c_str(), w, h, flags);
        if (!window) {
            SPDLOG_ERROR("SokolSurface: SDL_CreateWindow (GLES fallback) failed: {}",
                         SDL_GetError());
            m_ = std::make_unique<GlesImpl>();
            return;
        }
        SPDLOG_INFO("SokolSurface: backend=GLES3 (Vulkan bring-up failed after {})", c.why);
    } else {
        SPDLOG_INFO("SokolSurface: backend=GLES3 ({})", c.why);
    }
    auto gl = std::make_unique<GlesImpl>();
    gl->window = window;
    gl->ok = gl->init();
    m_ = std::move(gl);
}

SokolSurface::~SokolSurface() = default;

bool SokolSurface::valid() const { return m_->ok && sg_isvalid(); }
int SokolSurface::width() const { return m_->width; }
int SokolSurface::height() const { return m_->height; }
SDL_Window* SokolSurface::window() const { return m_->window; }

bool SokolSurface::acquireSwapchain(sg_swapchain& sc) {
    if (!valid()) return false;
    return m_->acquire(sc);
}

void SokolSurface::presentFrame(bool rendered) {
    if (!valid()) return;
    m_->present(rendered);
}


// ge 🎯T240: kTexFmtAstcLarge only when every ASTC block size past 4x4 is
// sampleable, so a server can use any of them.
static bool allLargeAstcSampleable() {
    for (int f = SG_PIXELFORMAT_ASTC_4x4_SRGBA + 1; f <= SG_PIXELFORMAT_ASTC_12x12_SRGBA; ++f)
        if (!sg_query_pixelformat(static_cast<sg_pixel_format>(f)).sample) return false;
    return true;
}

void SokolSurface::fillCapabilities(wire::PlayerCapabilities& out) const {
    out = wire::PlayerCapabilities{};
    out.magic = wire::kPlayerCapsMagic;
    out.version = wire::kPlayerCapsVersion;
    out.transports = wire::kTransportBitH264;
    if (!valid()) return;

    switch (sg_query_backend()) {
    case SG_BACKEND_VULKAN:
        out.sokolBackend = wire::kSokolBackendVulkan;
        out.shaderFormats = wire::kShaderFmtSpirvVk;
        out.transports |= wire::kTransportBitCommandStream;
        break;
    case SG_BACKEND_GLES3:
        out.sokolBackend = wire::kSokolBackendGles3;
        out.shaderFormats = wire::kShaderFmtGlsl300Es;
        out.transports |= wire::kTransportBitCommandStream;
        break;
    default:
        break;
    }

    uint32_t tex = wire::kTexFmtNone;
    if (sg_query_pixelformat(SG_PIXELFORMAT_ASTC_4x4_RGBA).sample) tex |= wire::kTexFmtAstc;
    if (sg_query_pixelformat(SG_PIXELFORMAT_ETC2_RGBA8).sample)    tex |= wire::kTexFmtEtc2;
    if (sg_query_pixelformat(SG_PIXELFORMAT_EAC_R11).sample)       tex |= wire::kTexFmtEacR11;
    if (allLargeAstcSampleable())                                   tex |= wire::kTexFmtAstcLarge;
    out.textureFormats = tex;
}

void SokolSurface::onBackground() {
    if (m_->ok) m_->background();
}

void SokolSurface::onForeground() {
    if (m_->ok) m_->foreground();
}

void SokolSurface::onResize(int pxW, int pxH) {
    // Each backend adopts the live window size on its next acquire.
    (void)pxW;
    (void)pxH;
}

void SokolSurface::captureNextFrame(CaptureSink sink) {
    m_->captureSink = std::move(sink);
}

} // namespace spyder
