cmake_minimum_required(VERSION 3.22)
project(SpyderPlayer LANGUAGES C CXX)
set(CMAKE_CXX_STANDARD 23)

# Self-contained player tree (no GE_ROOT / no libge).
# cpp → main → src → app → android → player  (5 levels)
get_filename_component(PLAYER_ROOT "${CMAKE_CURRENT_LIST_DIR}/../../../../.." REALPATH)
message(STATUS "PLAYER_ROOT=${PLAYER_ROOT}")
if(NOT EXISTS "${PLAYER_ROOT}/player_core.cpp")
    message(FATAL_ERROR "PLAYER_ROOT=${PLAYER_ROOT} missing player_core.cpp")
endif()

# ── 16 KB page alignment (🎯T75) ────────────────────────────────────
string(APPEND CMAKE_SHARED_LINKER_FLAGS " -Wl,-z,max-page-size=16384")

# SDL3 — must be vendored under player/vendor (vendored in-tree).
set(SDL_SRC "${PLAYER_ROOT}/vendor/github.com/libsdl-org/SDL")
if(NOT EXISTS "${SDL_SRC}/CMakeLists.txt")
    message(FATAL_ERROR
        "Missing ${SDL_SRC}. Vendor SDL3 under player/vendor for Android builds "
        "(self-contained).")
endif()
add_subdirectory(${SDL_SRC} ${CMAKE_CURRENT_BINARY_DIR}/SDL3)

set(SDL_IMAGE_SRC "${PLAYER_ROOT}/vendor/github.com/libsdl-org/SDL_image")
if(EXISTS "${SDL_IMAGE_SRC}/CMakeLists.txt")
    set(SDL3IMAGE_VENDORED OFF CACHE BOOL "" FORCE)
    add_subdirectory(${SDL_IMAGE_SRC} ${CMAKE_CURRENT_BINARY_DIR}/SDL3_image)
endif()

set(SDL_TTF_SRC "${PLAYER_ROOT}/vendor/github.com/libsdl-org/SDL_ttf")
if(EXISTS "${SDL_TTF_SRC}/CMakeLists.txt")
    set(SDLTTF_VENDORED ON CACHE BOOL "" FORCE)
    add_subdirectory(${SDL_TTF_SRC} ${CMAKE_CURRENT_BINARY_DIR}/SDL3_ttf)
endif()

# libopus (xiph/opus, BSD-3-Clause; NOTICES.md) decodes the game audio a ge
# stream server sends (ge 🎯T218).
set(OPUS_SRC "${PLAYER_ROOT}/vendor/github.com/xiph/opus")
set(OPUS_BUILD_PROGRAMS OFF CACHE BOOL "" FORCE)
set(OPUS_BUILD_TESTING OFF CACHE BOOL "" FORCE)
set(OPUS_BUILD_SHARED_LIBRARY OFF CACHE BOOL "" FORCE)
set(OPUS_INSTALL_PKG_CONFIG_MODULE OFF CACHE BOOL "" FORCE)
set(OPUS_INSTALL_CMAKE_CONFIG_MODULE OFF CACHE BOOL "" FORCE)
add_subdirectory(${OPUS_SRC} ${CMAKE_CURRENT_BINARY_DIR}/opus EXCLUDE_FROM_ALL)

set(FFMPEG_DIR ${PLAYER_ROOT}/vendor/ffmpeg)
set(LUNASVG_DIR ${PLAYER_ROOT}/vendor/lunasvg)
file(GLOB LUNASVG_SRC ${LUNASVG_DIR}/source/*.cpp)
file(GLOB PLUTOVG_SRC ${LUNASVG_DIR}/plutovg/source/*.c)

# Prefer GLOB so a missing path fails clearly with an empty list.
set(DEEPPARSER_DIR "${PLAYER_ROOT}/vendor/deepparser")
file(GLOB DEEPPARSER_SRC
    "${DEEPPARSER_DIR}/arena.c"
    "${DEEPPARSER_DIR}/liteparser.c"
    "${DEEPPARSER_DIR}/lp_tokenize.c"
    "${DEEPPARSER_DIR}/lp_unparse.c"
    "${DEEPPARSER_DIR}/parse.c"
)
list(LENGTH DEEPPARSER_SRC _dp_n)
message(STATUS "deepparser (${_dp_n}): ${DEEPPARSER_SRC}")
if(_dp_n LESS 5)
    message(FATAL_ERROR
        "expected 5 deepparser .c files under ${DEEPPARSER_DIR}, got ${_dp_n}. "
        "Contents: "
    )
    file(GLOB _all "${DEEPPARSER_DIR}/*")
    message(FATAL_ERROR "dir listing: ${_all}")
endif()

# ── sokol_gfx backends (🎯T256.3) ──────────────────────────────────
# sokol fixes its backend at compile time, so Vulkan and GLES3 each live in
# their own .so with hidden sg_* symbols and one exported bind function.
# libmain carries real sg_* forwarders (sokol_dispatch/) that call through the
# table of whichever backend SokolSurface_android.cpp binds at runtime.
# Regenerate the dispatch files after a sokol bump:
#   python3 player/tools/sokol-dispatch/gen.py
set(SOKOL_DISPATCH_DIR "${PLAYER_ROOT}/src/sokol_dispatch")
foreach(_backend gles vk)
    if(_backend STREQUAL "gles")
        set(_src "${PLAYER_ROOT}/src/SokolBackendGLES_android.c")
    else()
        set(_src "${PLAYER_ROOT}/src/SokolBackendVK_android.c")
    endif()
    add_library(spydersokol-${_backend} SHARED ${_src})
    target_include_directories(spydersokol-${_backend} PRIVATE
        ${PLAYER_ROOT}/src
        ${SOKOL_DISPATCH_DIR}
        ${PLAYER_ROOT}/vendor/sokol)
    set_target_properties(spydersokol-${_backend} PROPERTIES
        C_VISIBILITY_PRESET hidden)
    target_link_options(spydersokol-${_backend} PRIVATE "-Wl,--no-undefined")
endforeach()
# GLES calls link libGLESv3 directly; the Vulkan backend dlopen()s libvulkan.
target_link_libraries(spydersokol-gles PRIVATE GLESv3 EGL log)
target_link_libraries(spydersokol-vk PRIVATE dl log)

# 🎯T93.3 pigeon: the C core (vendor/pigeon) and its native deps (libsodium,
# quictls, ngtcp2), cooked by vendor/pigeon/build-deps.sh with 16 KB pages.
set(PIGEON_DIR ${PLAYER_ROOT}/vendor/pigeon)
set(PIGEON_DEPS ${PIGEON_DIR}/build/android-arm64)
execute_process(COMMAND ${PIGEON_DIR}/build-deps.sh android-arm64 RESULT_VARIABLE _pigeon_rc)
if(NOT _pigeon_rc EQUAL 0)
    message(FATAL_ERROR "pigeon deps failed (${PIGEON_DIR}/build-deps.sh android-arm64)")
endif()
set(PIGEON_C_SOURCES)
foreach(_f pigeon.c crypto.c noise.c record.c session.c session_gen.c
        session_handshake.c listener.c pairing.c pairing_driver_fsm.c
        pairingceremony_gen.c wire_gen.c ngtcp2_transport.c listener_ngtcp2.c)
    list(APPEND PIGEON_C_SOURCES ${PIGEON_DIR}/src/${_f})
endforeach()
add_library(pigeon_core STATIC ${PIGEON_C_SOURCES})
target_compile_definitions(pigeon_core PRIVATE PIGEON_CRYPTO_LIBSODIUM PIGEON_MAX_MSG=1048576)
target_include_directories(pigeon_core
    PUBLIC ${PIGEON_DIR}/include
    PRIVATE ${PIGEON_DIR}/include/pigeon ${PIGEON_DIR}/src ${PIGEON_DEPS}/include)
target_link_libraries(pigeon_core PUBLIC
    ${PIGEON_DEPS}/lib/libngtcp2_crypto_quictls.a
    ${PIGEON_DEPS}/lib/libngtcp2.a
    ${PIGEON_DEPS}/lib/libssl.a
    ${PIGEON_DEPS}/lib/libcrypto.a
    ${PIGEON_DEPS}/lib/libsodium.a)

add_library(main SHARED
    ${CMAKE_CURRENT_SOURCE_DIR}/main.cpp
    ${PLAYER_ROOT}/player_core.cpp
    ${PLAYER_ROOT}/player_pigeon.cpp
    ${PLAYER_ROOT}/src/PigeonLink.cpp
    ${PLAYER_ROOT}/src/PigeonFraming.cpp
    ${PLAYER_ROOT}/src/LocalNetwork_android.cpp
    ${PLAYER_ROOT}/src/SecretStore_android.cpp
    ${PLAYER_ROOT}/src/player_orientation_stub.cpp
    ${PLAYER_ROOT}/src/PlayerWireBridge.cpp
    ${PLAYER_ROOT}/src/PerfMeter.cpp
    ${PLAYER_ROOT}/src/PerfSession.cpp
    ${PLAYER_ROOT}/src/PerfGpu.cpp
    ${PLAYER_ROOT}/src/GpuTimer_android.cpp
    ${PLAYER_ROOT}/src/PerfOverlay_android.cpp
    ${PLAYER_ROOT}/src/GlassEffects.cpp
    ${PLAYER_ROOT}/src/GlassEffects_android.cpp
    ${PLAYER_ROOT}/src/PlayerIap.cpp
    ${PLAYER_ROOT}/src/IapSheet_android.cpp
    ${PLAYER_ROOT}/src/WebSocketClient.cpp
    ${PLAYER_ROOT}/src/PlayerRender.cpp
    ${PLAYER_ROOT}/src/CmdStream.cpp
    ${PLAYER_ROOT}/src/CmdStreamSg.cpp
    ${PLAYER_ROOT}/src/SokolReplay.cpp
    ${PLAYER_ROOT}/src/SokolVideoQuad.cpp
    ${PLAYER_ROOT}/src/SokolSurface_android.cpp
    ${PLAYER_ROOT}/src/VkProbe_android.c
    ${SOKOL_DISPATCH_DIR}/spyder_sokol_dispatch.c
    ${PLAYER_ROOT}/src/BlobStore.cpp
    ${PLAYER_ROOT}/src/UdpTcpTunnel.cpp
    ${PLAYER_ROOT}/src/Signal.cpp
    ${PLAYER_ROOT}/src/Resource.cpp
    ${PLAYER_ROOT}/src/FileIO.cpp
    ${PLAYER_ROOT}/src/svg.cpp
    ${PLAYER_ROOT}/src/text.cpp
    ${PLAYER_ROOT}/src/FontLoader_android.cpp
    ${PLAYER_ROOT}/src/Immersive_android.cpp
    ${PLAYER_ROOT}/src/CutoutInsets_android.cpp
    ${PLAYER_ROOT}/src/MotionStream.cpp
    ${PLAYER_ROOT}/src/Attitude_android.cpp
    ${PLAYER_ROOT}/src/player_stubs.cpp
    ${PLAYER_ROOT}/src/player_sprite_stub.cpp
    ${PLAYER_ROOT}/src/StreamAudio.cpp
    ${PLAYER_ROOT}/src/AudioPlayout.cpp
    ${PLAYER_ROOT}/src/AudioFocus_android.cpp
    ${PLAYER_ROOT}/src/audio.cpp
    ${PLAYER_ROOT}/src/VideoDecoder_android.cpp
    ${PLAYER_ROOT}/src/VideoDecoder_ffmpeg.cpp
    ${PLAYER_ROOT}/vendor/src/sqlite3.c
    ${PLAYER_ROOT}/vendor/src/sqlpipe.cpp
    ${PLAYER_ROOT}/vendor/src/lz4.c
    ${DEEPPARSER_SRC}
    ${LUNASVG_SRC}
    ${PLUTOVG_SRC}
)

target_compile_definitions(main PRIVATE
    SPYDER_ANDROID
    ASIO_STANDALONE
    SQLITE_ENABLE_SESSION
    SQLITE_ENABLE_PREUPDATE_HOOK
    SQLITE_ENABLE_DESERIALIZE
    LUNASVG_BUILD_STATIC
)

target_include_directories(main PRIVATE
    ${PLAYER_ROOT}/include
    ${PLAYER_ROOT}/src
    ${PLAYER_ROOT}
    ${PLAYER_ROOT}/vendor/include
    ${PLAYER_ROOT}/vendor/spdlog/include
    ${PLAYER_ROOT}/vendor/asio/include
    ${PLAYER_ROOT}/vendor/deepparser
    ${PLAYER_ROOT}/vendor/lunasvg/include
    ${PLAYER_ROOT}/vendor/lunasvg/plutovg/include
    ${PLAYER_ROOT}/vendor/freetype/include
    ${PLAYER_ROOT}/vendor/sokol
    ${SOKOL_DISPATCH_DIR}
    ${FFMPEG_DIR}/include
    # Full tree so #include <libavcodec/avcodec.h> resolves (same as spyder player path).
    ${PLAYER_ROOT}/vendor/github.com/FFmpeg/FFmpeg
)

target_link_libraries(main PRIVATE
    opus
    pigeon_core
    SDL3::SDL3
    spydersokol-gles
    spydersokol-vk
    vulkan
    GLESv3
    android
    mediandk
    log
    z
)
if(TARGET SDL3_image::SDL3_image)
    target_link_libraries(main PRIVATE SDL3_image::SDL3_image)
endif()
if(TARGET SDL3_ttf::SDL3_ttf)
    target_link_libraries(main PRIVATE SDL3_ttf::SDL3_ttf freetype)
endif()
if(EXISTS "${FFMPEG_DIR}/lib/android-arm64/libavcodec.a")
    target_link_libraries(main PRIVATE
        ${FFMPEG_DIR}/lib/android-arm64/libavcodec.a
        ${FFMPEG_DIR}/lib/android-arm64/libavutil.a)
else()
    message(FATAL_ERROR "missing FFmpeg android-arm64 under ${FFMPEG_DIR}")
endif()
