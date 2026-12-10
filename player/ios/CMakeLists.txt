# Spyder stream player — iOS (device + simulator).
# Self-contained: sources + vendor under player/; no GE_ROOT / libge.
#
# Three orientation packaging variants (🎯T154.3):
#   Player / PlayerLand / PlayerPort
#
#   cd player/ios && cmake -B build/xcode -G Xcode
#   cmake --build build/xcode --config Debug --target PlayerLand -- -sdk iphonesimulator
cmake_minimum_required(VERSION 3.28)
project(Player LANGUAGES C CXX OBJCXX)
set(CMAKE_CXX_STANDARD 23)
set(CMAKE_XCODE_LINK_BUILD_PHASE_MODE KNOWN_LOCATION)

set(PLAYER_ROOT ${CMAKE_CURRENT_SOURCE_DIR}/..)
if(NOT EXISTS "${PLAYER_ROOT}/player_core.cpp")
    message(FATAL_ERROR "PLAYER_ROOT=${PLAYER_ROOT} missing player_core.cpp")
endif()

# libopus (xiph/opus, BSD-3-Clause; NOTICES.md) decodes the game audio a ge
# stream server sends (ge 🎯T218). Its sources compile straight into each
# player target, with opus's flags on those files only (as player/Makefile
# does): linking opus's own CMake target under the Xcode generator leaves
# -lopus without the library's build dir on the search path. The file lists
# are the library's own manifests. Float build, portable C.
set(OPUS_SRC "${PLAYER_ROOT}/vendor/github.com/xiph/opus")
function(player_opus_sources out mk var)
    file(READ "${OPUS_SRC}/${mk}" txt)
    string(REPLACE "\\\n" " " txt "${txt}")
    string(REGEX MATCH "(^|\n)${var} = [^\n]*" line "${txt}")
    string(REGEX REPLACE "^\n?${var} = " "" line "${line}")
    separate_arguments(files UNIX_COMMAND "${line}")
    if(NOT files)
        message(FATAL_ERROR "no ${var} in ${OPUS_SRC}/${mk}")
    endif()
    list(TRANSFORM files PREPEND "${OPUS_SRC}/")
    set(${out} ${files} PARENT_SCOPE)
endfunction()
player_opus_sources(_celt celt_sources.mk CELT_SOURCES)
player_opus_sources(_silk silk_sources.mk SILK_SOURCES)
player_opus_sources(_silk_float silk_sources.mk SILK_SOURCES_FLOAT)
player_opus_sources(_opus opus_sources.mk OPUS_SOURCES)
player_opus_sources(_opus_float opus_sources.mk OPUS_SOURCES_FLOAT)
set(OPUS_FILES ${_celt} ${_silk} ${_silk_float} ${_opus} ${_opus_float})
set_source_files_properties(${OPUS_FILES} PROPERTIES
    COMPILE_DEFINITIONS "OPUS_BUILD;USE_ALLOCA;HAVE_LRINTF;HAVE_LRINT"
    INCLUDE_DIRECTORIES "${OPUS_SRC}/include;${OPUS_SRC}/celt;${OPUS_SRC}/silk;${OPUS_SRC}/silk/float")

set(LUNASVG_DIR ${PLAYER_ROOT}/vendor/lunasvg)
file(GLOB LUNASVG_SRC ${LUNASVG_DIR}/source/*.cpp)
file(GLOB PLUTOVG_SRC ${LUNASVG_DIR}/plutovg/source/*.c)

set(PLAYER_SOURCES
    ${CMAKE_CURRENT_SOURCE_DIR}/main.mm
    ${CMAKE_CURRENT_SOURCE_DIR}/KeychainStore.mm
    ${PLAYER_ROOT}/player_core.cpp
    ${PLAYER_ROOT}/src/player_orientation_ios.mm
    ${PLAYER_ROOT}/src/PlayerWireBridge.cpp
    ${PLAYER_ROOT}/src/PerfMeter.cpp
    ${PLAYER_ROOT}/src/PerfSession.cpp
    ${PLAYER_ROOT}/src/PerfGpu.cpp
    ${PLAYER_ROOT}/src/GlassEffects.cpp
    ${PLAYER_ROOT}/src/GlassEffects_ios.mm
    ${PLAYER_ROOT}/src/PlayerIap.cpp
    ${PLAYER_ROOT}/src/IapSheet_ios.mm
    ${PLAYER_ROOT}/src/WebSocketClient.cpp
    ${PLAYER_ROOT}/src/VideoDecoder_apple.mm
    ${PLAYER_ROOT}/src/PlayerRender.cpp
    ${PLAYER_ROOT}/src/CmdStream.cpp
    ${PLAYER_ROOT}/src/BlobStore.cpp
    ${PLAYER_ROOT}/src/UdpTcpTunnel.cpp
    ${PLAYER_ROOT}/src/CmdStreamSg.cpp
    ${PLAYER_ROOT}/src/SokolSurface_apple.mm
    ${PLAYER_ROOT}/src/SokolReplay.cpp
    ${PLAYER_ROOT}/src/SokolVideoQuad.cpp
    ${PLAYER_ROOT}/src/Signal.cpp
    ${PLAYER_ROOT}/src/Resource.cpp
    ${PLAYER_ROOT}/src/FileIO.cpp
    ${PLAYER_ROOT}/src/svg.cpp
    ${PLAYER_ROOT}/src/text.cpp
    ${PLAYER_ROOT}/src/FontLoader_apple.mm
    ${PLAYER_ROOT}/src/Immersive_apple.mm
    ${PLAYER_ROOT}/src/CutoutInsets_stub.cpp
    ${PLAYER_ROOT}/src/MotionStream.cpp
    ${PLAYER_ROOT}/src/Attitude_apple.mm
    ${PLAYER_ROOT}/src/player_stubs.cpp
    ${PLAYER_ROOT}/src/player_sprite_stub.cpp
    ${PLAYER_ROOT}/src/StreamAudio.cpp
    ${PLAYER_ROOT}/src/AudioPlayout.cpp
    ${PLAYER_ROOT}/src/AudioFocus_ios.mm
    ${PLAYER_ROOT}/src/audio.cpp
    ${PLAYER_ROOT}/vendor/src/sqlite3.c
    ${PLAYER_ROOT}/vendor/src/sqlpipe.cpp
    ${PLAYER_ROOT}/vendor/src/lz4.c
    ${PLAYER_ROOT}/vendor/deepparser/arena.c
    ${PLAYER_ROOT}/vendor/deepparser/liteparser.c
    ${PLAYER_ROOT}/vendor/deepparser/lp_tokenize.c
    ${PLAYER_ROOT}/vendor/deepparser/lp_unparse.c
    ${PLAYER_ROOT}/vendor/deepparser/parse.c
    ${LUNASVG_SRC}
    ${PLUTOVG_SRC}
)

# 🎯T93.3 pigeon: the C core (vendor/pigeon) compiled here, its native deps
# (libsodium, quictls, ngtcp2) cooked per SDK by vendor/pigeon/build-deps.sh.
set(PIGEON_DIR ${PLAYER_ROOT}/vendor/pigeon)
foreach(_sdk iphoneos iphonesimulator)
    execute_process(COMMAND ${PIGEON_DIR}/build-deps.sh ${_sdk} RESULT_VARIABLE _rc)
    if(NOT _rc EQUAL 0)
        message(FATAL_ERROR "pigeon deps for ${_sdk} failed (${PIGEON_DIR}/build-deps.sh ${_sdk})")
    endif()
endforeach()
set(PIGEON_C_SOURCES)
foreach(_f pigeon.c crypto.c noise.c record.c session.c session_gen.c
        session_handshake.c listener.c pairing.c pairing_driver_fsm.c
        pairingceremony_gen.c wire_gen.c ngtcp2_transport.c listener_ngtcp2.c)
    list(APPEND PIGEON_C_SOURCES ${PIGEON_DIR}/src/${_f})
endforeach()
set_source_files_properties(${PIGEON_C_SOURCES} PROPERTIES
    COMPILE_DEFINITIONS "PIGEON_CRYPTO_LIBSODIUM;PIGEON_MAX_MSG=1048576"
    INCLUDE_DIRECTORIES "${PIGEON_DIR}/include/pigeon;${PIGEON_DIR}/src;${PIGEON_DIR}/build/iphoneos/include")
list(APPEND PLAYER_SOURCES
    ${PLAYER_ROOT}/player_pigeon.cpp
    ${PLAYER_ROOT}/src/PigeonLink.cpp
    ${PLAYER_ROOT}/src/PigeonFraming.cpp
    ${PLAYER_ROOT}/src/LocalNetwork_stub.cpp
    ${PLAYER_ROOT}/src/SecretStore_ios.mm
    ${PIGEON_C_SOURCES}
    ${OPUS_FILES})

set_source_files_properties(${PLAYER_ROOT}/src/SokolSurface_apple.mm
    PROPERTIES COMPILE_FLAGS "-fobjc-arc")

set(SDL_DEVICE_DIR ${PLAYER_ROOT}/vendor/sdl3/lib/ios-arm64)
set(SDL_SIM_DIR ${PLAYER_ROOT}/vendor/sdl3/lib/ios-arm64-simulator)

function(add_player_variant target_name bundle_id info_plist xcassets_dir)
    add_executable(${target_name} MACOSX_BUNDLE ${PLAYER_SOURCES})

    target_compile_definitions(${target_name} PRIVATE
        ASIO_STANDALONE
        SPYDER_IOS
        SQLITE_ENABLE_SESSION
        SQLITE_ENABLE_PREUPDATE_HOOK
        SQLITE_ENABLE_DESERIALIZE
        LUNASVG_BUILD_STATIC
    )

    target_include_directories(${target_name} PRIVATE
        ${PLAYER_ROOT}/include
        ${PLAYER_ROOT}/src
        ${PLAYER_ROOT}
        ${PLAYER_ROOT}/vendor/include
        ${PLAYER_ROOT}/vendor/spdlog/include
        ${PLAYER_ROOT}/vendor/asio/include
        ${PLAYER_ROOT}/vendor/SDL/include
        ${PLAYER_ROOT}/vendor/sdl3/include
        ${PLAYER_ROOT}/vendor/freetype/include
        ${PLAYER_ROOT}/vendor/deepparser
        ${PLAYER_ROOT}/vendor/lunasvg/include
        ${PLAYER_ROOT}/vendor/lunasvg/plutovg/include
        ${PLAYER_ROOT}/vendor/sokol
        ${PIGEON_DIR}/include
        ${CMAKE_CURRENT_SOURCE_DIR}
    )

    target_include_directories(${target_name} PRIVATE ${OPUS_SRC}/include)
    target_link_libraries(${target_name} PRIVATE
        -lSDL3
        -lSDL3_image
        -lSDL3_ttf
        -lfreetype
        -lharfbuzz
        -lplutosvg
        -lplutovg
        -lngtcp2_crypto_quictls
        -lngtcp2
        -lssl
        -lcrypto
        -lsodium
    )

    target_link_libraries(${target_name} PRIVATE
        "-framework Foundation"
        "-framework UIKit"
        "-framework Metal"
        "-framework MetalKit"
        "-framework QuartzCore"
        "-framework CoreGraphics"
        "-framework CoreFoundation"
        "-framework CoreText"
        "-framework CoreMedia"
        "-framework CoreVideo"
        "-framework AudioToolbox"
        "-framework AVFoundation"
        "-framework GameController"
        "-framework CoreHaptics"
        "-framework CoreMotion"
        "-framework VideoToolbox"
        "-framework Security"
        "-framework ImageIO"
        "-framework OpenGLES"
        "-framework MobileCoreServices"
        "-framework CFNetwork"
        "-framework CoreBluetooth"
        "-framework StoreKit"  # 🎯T219.5 glass review prompt
        "-lobjc"
    )

    # App icon catalog (distinct per variant — L / P badges on Land / Port).
    set(_assets "${CMAKE_CURRENT_SOURCE_DIR}/${xcassets_dir}")
    if(EXISTS "${_assets}")
        target_sources(${target_name} PRIVATE "${_assets}")
        set_source_files_properties("${_assets}" PROPERTIES
            MACOSX_PACKAGE_LOCATION Resources)
    endif()

    set_target_properties(${target_name} PROPERTIES
        MACOSX_BUNDLE_GUI_IDENTIFIER ${bundle_id}
        MACOSX_BUNDLE_BUNDLE_VERSION 1
        MACOSX_BUNDLE_SHORT_VERSION_STRING "1.0"
        MACOSX_BUNDLE_INFO_PLIST ${CMAKE_CURRENT_SOURCE_DIR}/${info_plist}
        XCODE_ATTRIBUTE_TARGETED_DEVICE_FAMILY "1,2"
        XCODE_ATTRIBUTE_SUPPORTED_PLATFORMS "iphoneos iphonesimulator"
        XCODE_ATTRIBUTE_PRODUCT_BUNDLE_IDENTIFIER ${bundle_id}
        XCODE_ATTRIBUTE_PRODUCT_NAME ${target_name}
        XCODE_ATTRIBUTE_ASSETCATALOG_COMPILER_APPICON_NAME AppIcon
        XCODE_ATTRIBUTE_DEVELOPMENT_TEAM "SWA3H3N7TW"
        XCODE_ATTRIBUTE_CODE_SIGN_STYLE "Automatic"
        XCODE_GENERATE_SCHEME TRUE
        XCODE_SCHEME_ENABLE_GPU_API_VALIDATION OFF
        XCODE_ATTRIBUTE_IPHONEOS_DEPLOYMENT_TARGET 16.3
        # One output dir per SDK (Debug-iphoneos / Debug-iphonesimulator):
        # CMake's default <config>/ dir is shared, so a device build
        # overwrote the simulator .app (sokol's Metal backend differs
        # between the two). launch_player looks in these per-SDK dirs.
        XCODE_ATTRIBUTE_CONFIGURATION_BUILD_DIR "${CMAKE_BINARY_DIR}/$(CONFIGURATION)$(EFFECTIVE_PLATFORM_NAME)"
        "XCODE_ATTRIBUTE_LIBRARY_SEARCH_PATHS[sdk=iphoneos*]" "${SDL_DEVICE_DIR} ${PIGEON_DIR}/build/iphoneos/lib"
        "XCODE_ATTRIBUTE_LIBRARY_SEARCH_PATHS[sdk=iphonesimulator*]" "${SDL_SIM_DIR} ${PIGEON_DIR}/build/iphonesimulator/lib"
    )
endfunction()

# Don't-care keeps the historic name "Player" / com.spyder.player.
add_player_variant(Player     com.spyder.player      Info.plist      Assets-Player.xcassets)
add_player_variant(PlayerLand com.spyder.player.land Info-Land.plist Assets-PlayerLand.xcassets)
add_player_variant(PlayerPort com.spyder.player.port Info-Port.plist Assets-PlayerPort.xcassets)
