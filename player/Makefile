# Spyder player — self-contained stream glass (desktop).
#
# Speaks the GE stream wire (H.264 / SP2I / SP2S / SP2T) via spyder's stream
# relay. No link against the ge engine; no GE_ROOT. Protocol compatibility is
# the only contract with ge game servers.
#
#   make -C player
#   make player   # from spyder repo root

PLAYER_ROOT := $(abspath $(CURDIR))
SPYDER_ROOT := $(abspath $(CURDIR)/..)
BUILD_DIR   := $(PLAYER_ROOT)/build

# libopus (xiph/opus, BSD-3-Clause; NOTICES.md) decodes the game audio a ge
# stream server sends (ge 🎯T218). Float build, portable C; the source lists
# are the library's own manifests.
OPUS_DIR := $(PLAYER_ROOT)/vendor/github.com/xiph/opus
include $(OPUS_DIR)/celt_sources.mk
include $(OPUS_DIR)/silk_sources.mk
include $(OPUS_DIR)/opus_sources.mk
OPUS_SRC = $(addprefix $(OPUS_DIR)/,$(CELT_SOURCES) $(SILK_SOURCES) \
	$(SILK_SOURCES_FLOAT) $(OPUS_SOURCES) $(OPUS_SOURCES_FLOAT))
OPUS_CFLAGS = -DOPUS_BUILD -DUSE_ALLOCA -DHAVE_LRINTF -DHAVE_LRINT \
	-I$(OPUS_DIR)/celt -I$(OPUS_DIR)/silk -I$(OPUS_DIR)/silk/float

CXX    ?= clang++
CC     ?= clang
PLAYER := $(SPYDER_ROOT)/bin/player

INCLUDES = \
	-I$(PLAYER_ROOT)/include \
	-I$(PLAYER_ROOT)/src \
	-I$(PLAYER_ROOT) \
	-I$(PLAYER_ROOT)/vendor/include \
	-I$(PLAYER_ROOT)/vendor/spdlog/include \
	-I$(PLAYER_ROOT)/vendor/asio/include \
	-I$(PLAYER_ROOT)/vendor/SDL/include \
	-I$(PLAYER_ROOT)/vendor/sdl3/include \
	-I$(PLAYER_ROOT)/vendor/freetype/include \
	-I$(PLAYER_ROOT)/vendor/deepparser \
	-I$(PLAYER_ROOT)/vendor/lunasvg/include \
	-I$(PLAYER_ROOT)/vendor/lunasvg/plutovg/include \
	-I$(PLAYER_ROOT)/vendor/sokol \
	-I$(PLAYER_ROOT)/vendor/pigeon/include \
	-I$(PLAYER_ROOT)/vendor/github.com/xiph/opus/include

DEFS = \
	-DSQLITE_ENABLE_SESSION -DSQLITE_ENABLE_PREUPDATE_HOOK -DSQLITE_ENABLE_DESERIALIZE \
	-DLUNASVG_BUILD_STATIC \
	-DASIO_STANDALONE \
	-DSPYDER_DESKTOP

CXXFLAGS ?= -std=c++20 -O2 -fobjc-arc
CFLAGS   ?= -std=c11 -O2

SDL_LIBS = \
	$(PLAYER_ROOT)/vendor/sdl3/lib/macos-arm64/libSDL3.a \
	$(PLAYER_ROOT)/vendor/sdl3/lib/macos-arm64/libSDL3_image.a \
	$(PLAYER_ROOT)/vendor/sdl3/lib/macos-arm64/libSDL3_ttf.a \
	$(PLAYER_ROOT)/vendor/sdl3/lib/macos-arm64/libfreetype.a \
	$(PLAYER_ROOT)/vendor/sdl3/lib/macos-arm64/libharfbuzz.a \
	$(PLAYER_ROOT)/vendor/sdl3/lib/macos-arm64/libplutosvg.a \
	$(PLAYER_ROOT)/vendor/sdl3/lib/macos-arm64/libplutovg.a

FRAMEWORKS = \
	-framework Metal -framework MetalKit -framework QuartzCore \
	-framework Cocoa -framework IOKit -framework CoreFoundation \
	-framework Carbon -framework CoreAudio -framework AudioToolbox \
	-framework CoreHaptics -framework GameController -framework CoreVideo \
	-framework ForceFeedback -framework AVFoundation -framework CoreMedia \
	-framework UniformTypeIdentifiers -framework CoreGraphics \
	-framework VideoToolbox -framework CoreMotion -framework StoreKit \
	-framework Security

CXX_SRC = \
	$(PLAYER_ROOT)/main.cpp \
	$(PLAYER_ROOT)/player_core.cpp \
	$(PLAYER_ROOT)/player_pigeon.cpp \
	$(PLAYER_ROOT)/src/PigeonLink.cpp \
	$(PLAYER_ROOT)/src/PigeonFraming.cpp \
	$(PLAYER_ROOT)/src/LocalNetwork_stub.cpp \
	$(PLAYER_ROOT)/src/SecretStore_file.cpp \
	$(PLAYER_ROOT)/src/PlayerRender.cpp \
	$(PLAYER_ROOT)/src/PlayerWireBridge.cpp \
	$(PLAYER_ROOT)/src/PerfMeter.cpp \
	$(PLAYER_ROOT)/src/PerfSession.cpp \
	$(PLAYER_ROOT)/src/PerfGpu.cpp \
	$(PLAYER_ROOT)/src/GlassEffects.cpp \
	$(PLAYER_ROOT)/src/GlassEffects_desktop.cpp \
	$(PLAYER_ROOT)/src/PlayerIap.cpp \
	$(PLAYER_ROOT)/src/IapSheet_sdl.cpp \
	$(PLAYER_ROOT)/src/WebSocketClient.cpp \
	$(PLAYER_ROOT)/src/CmdStream.cpp \
	$(PLAYER_ROOT)/src/BlobStore.cpp \
	$(PLAYER_ROOT)/src/UdpTcpTunnel.cpp \
	$(PLAYER_ROOT)/src/CmdStreamSg.cpp \
	$(PLAYER_ROOT)/src/SokolReplay.cpp \
	$(PLAYER_ROOT)/src/SokolVideoQuad.cpp \
	$(PLAYER_ROOT)/src/Signal.cpp \
	$(PLAYER_ROOT)/src/Resource.cpp \
	$(PLAYER_ROOT)/src/FileIO.cpp \
	$(PLAYER_ROOT)/src/svg.cpp \
	$(PLAYER_ROOT)/src/text.cpp \
	$(PLAYER_ROOT)/src/Immersive_stub.cpp \
	$(PLAYER_ROOT)/src/CutoutInsets_stub.cpp \
	$(PLAYER_ROOT)/src/MotionStream.cpp \
	$(PLAYER_ROOT)/src/Attitude_stub.cpp \
	$(PLAYER_ROOT)/src/player_orientation_stub.cpp \
	$(PLAYER_ROOT)/src/player_sprite_stub.cpp \
	$(PLAYER_ROOT)/src/player_stubs.cpp \
	$(PLAYER_ROOT)/src/StreamAudio.cpp \
	$(PLAYER_ROOT)/src/AudioPlayout.cpp \
	$(PLAYER_ROOT)/src/AudioFocus_stub.cpp \
	$(PLAYER_ROOT)/src/audio.cpp \
	$(PLAYER_ROOT)/vendor/src/sqlpipe.cpp \
	$(wildcard $(PLAYER_ROOT)/vendor/lunasvg/source/*.cpp)

MM_SRC = \
	$(PLAYER_ROOT)/src/SokolSurface_apple.mm \
	$(PLAYER_ROOT)/src/VideoDecoder_apple.mm \
	$(PLAYER_ROOT)/src/FontLoader_apple.mm

C_SRC = \
	$(PLAYER_ROOT)/vendor/src/sqlite3.c \
	$(PLAYER_ROOT)/vendor/src/lz4.c \
	$(PLAYER_ROOT)/vendor/deepparser/arena.c \
	$(PLAYER_ROOT)/vendor/deepparser/liteparser.c \
	$(PLAYER_ROOT)/vendor/deepparser/lp_tokenize.c \
	$(PLAYER_ROOT)/vendor/deepparser/lp_unparse.c \
	$(PLAYER_ROOT)/vendor/deepparser/parse.c \
	$(wildcard $(PLAYER_ROOT)/vendor/lunasvg/plutovg/source/*.c) \
	$(OPUS_SRC)

# 🎯T93.3 pigeon C core (vendor/pigeon, copied from pigeon master) and its
# native deps (libsodium, quictls, ngtcp2: submodules, cooked by
# vendor/pigeon/build-deps.sh into vendor/pigeon/build/macos).
.DEFAULT_GOAL := all
PIGEON_DIR  := $(PLAYER_ROOT)/vendor/pigeon
PIGEON_DEPS := $(PIGEON_DIR)/build/macos
PIGEON_SRC = $(addprefix $(PIGEON_DIR)/src/, \
	pigeon.c crypto.c noise.c record.c session.c session_gen.c \
	session_handshake.c listener.c pairing.c pairing_driver_fsm.c \
	pairingceremony_gen.c wire_gen.c ngtcp2_transport.c listener_ngtcp2.c)
PIGEON_OBJ = $(patsubst $(PLAYER_ROOT)/%.c,$(BUILD_DIR)/%.o,$(PIGEON_SRC))
PIGEON_CFLAGS = -std=c11 -O2 -DPIGEON_CRYPTO_LIBSODIUM -DPIGEON_MAX_MSG=1048576 \
	-I$(PIGEON_DIR)/include -I$(PIGEON_DIR)/include/pigeon -I$(PIGEON_DIR)/src \
	-I$(PIGEON_DEPS)/include
PIGEON_LIBS = $(addprefix $(PIGEON_DEPS)/lib/, \
	libngtcp2_crypto_quictls.a libngtcp2.a libssl.a libcrypto.a libsodium.a)

$(PIGEON_DEPS)/.stamp:
	$(PIGEON_DIR)/build-deps.sh macos

$(PIGEON_OBJ): $(BUILD_DIR)/vendor/pigeon/%.o: $(PIGEON_DIR)/%.c $(PIGEON_DEPS)/.stamp
	@mkdir -p $(dir $@)
	$(CC) $(PIGEON_CFLAGS) -MMD -MP -c $< -o $@

CXX_OBJ = $(patsubst $(PLAYER_ROOT)/%.cpp,$(BUILD_DIR)/%.o,$(filter %.cpp,$(CXX_SRC)))
MM_OBJ  = $(patsubst $(PLAYER_ROOT)/%.mm,$(BUILD_DIR)/%.o,$(MM_SRC))
C_OBJ   = $(patsubst $(PLAYER_ROOT)/%.c,$(BUILD_DIR)/%.o,$(C_SRC))
OBJS    = $(CXX_OBJ) $(MM_OBJ) $(C_OBJ) $(PIGEON_OBJ)

.PHONY: all player clean check-wire check-blobstore check-perf check-audio-playout check-ios-variants check-motion check-pigeon-framing check-sigpipe web check-wire-web

all: player

player: $(PLAYER)

# ── Browser player (🎯T101): same C++ tree compiled to wasm ──────────────
#
# Web-specific TUs swap in for the platform ones: browser WebSocket API
# replaces asio, WebCodecs H.264 leg (🎯T101.5), no system fonts.
# SDL3 + freetype are prebuilt for wasm under vendor/sdl3/lib/web-wasm/
# (built from the vendored sources via emcmake; see README).
WEB_DIR      := $(PLAYER_ROOT)/web
WEB_DIST     := $(WEB_DIR)/dist
WEB_BUILD    := $(BUILD_DIR)/web
EMCC         ?= em++
EMCC_C       ?= emcc

WEB_CXX_SRC = \
	$(PLAYER_ROOT)/main.cpp \
	$(PLAYER_ROOT)/player_core.cpp \
	$(PLAYER_ROOT)/src/PlayerRender.cpp \
	$(PLAYER_ROOT)/src/PlayerWireBridge.cpp \
	$(PLAYER_ROOT)/src/PerfMeter.cpp \
	$(PLAYER_ROOT)/src/PerfSession.cpp \
	$(PLAYER_ROOT)/src/GlassEffects.cpp \
	$(PLAYER_ROOT)/src/GlassEffects_desktop.cpp \
	$(PLAYER_ROOT)/src/PlayerIap.cpp \
	$(PLAYER_ROOT)/src/IapSheet_sdl.cpp \
	$(PLAYER_ROOT)/src/WebSocketClient_web.cpp \
	$(PLAYER_ROOT)/src/VideoDecoder_web.cpp \
	$(PLAYER_ROOT)/src/FontLoader_web.cpp \
	$(PLAYER_ROOT)/src/CmdStream.cpp \
	$(PLAYER_ROOT)/src/BlobStore.cpp \
	$(PLAYER_ROOT)/src/UdpTcpTunnel.cpp \
	$(PLAYER_ROOT)/src/Signal.cpp \
	$(PLAYER_ROOT)/src/Resource.cpp \
	$(PLAYER_ROOT)/src/FileIO.cpp \
	$(PLAYER_ROOT)/src/svg.cpp \
	$(PLAYER_ROOT)/src/text.cpp \
	$(PLAYER_ROOT)/src/Immersive_stub.cpp \
	$(PLAYER_ROOT)/src/CutoutInsets_stub.cpp \
	$(PLAYER_ROOT)/src/MotionStream.cpp \
	$(PLAYER_ROOT)/src/Attitude_stub.cpp \
	$(PLAYER_ROOT)/src/player_orientation_stub.cpp \
	$(PLAYER_ROOT)/src/player_sprite_stub.cpp \
	$(PLAYER_ROOT)/src/player_stubs.cpp \
	$(PLAYER_ROOT)/src/StreamAudio.cpp \
	$(PLAYER_ROOT)/src/AudioPlayout.cpp \
	$(PLAYER_ROOT)/src/AudioFocus_stub.cpp \
	$(PLAYER_ROOT)/src/audio.cpp \
	$(PLAYER_ROOT)/vendor/src/sqlpipe.cpp \
	$(wildcard $(PLAYER_ROOT)/vendor/lunasvg/source/*.cpp)

WEB_DEFS = \
	-DSQLITE_ENABLE_SESSION -DSQLITE_ENABLE_PREUPDATE_HOOK -DSQLITE_ENABLE_DESERIALIZE \
	-DSQLITE_OMIT_LOAD_EXTENSION -DSQLITE_THREADSAFE=0 \
	-DLUNASVG_BUILD_STATIC \
	-DSPYDER_DESKTOP \
	-DSPYDER_PLAYER_NO_SOKOL

# Classic (JS) exception catching: the player relies on try/catch (sqlpipe,
# FontLoader) and ASYNCIFY does not compose with -fwasm-exceptions.
WEB_COMMON_FLAGS = -O2 -sDISABLE_EXCEPTION_CATCHING=0
WEB_CXXFLAGS = -std=c++20 $(WEB_COMMON_FLAGS)
# gnu11, not c11: strict C11 hides POSIX strcasecmp (deepparser) on emcc.
WEB_CFLAGS   = -std=gnu11 -O2

WEB_LINK_FLAGS = \
	-sASYNCIFY -sALLOW_MEMORY_GROWTH \
	-sMIN_WEBGL_VERSION=2 -sMAX_WEBGL_VERSION=2 \
	-sENVIRONMENT=web -sEXIT_RUNTIME=1 \
	-sSTACK_SIZE=1048576 \
	-lwebsocket.js -lidbfs.js \
	--pre-js $(WEB_DIR)/durable-state.js \
	-sDISABLE_EXCEPTION_CATCHING=0 \
	-sEXCEPTION_STACK_TRACES=1 \
	-sEXPORTED_FUNCTIONS=['_main','_spyder_wc_on_frame_iyuv','_malloc','_free']

WEB_SDL_LIBS = \
	$(PLAYER_ROOT)/vendor/sdl3/lib/web-wasm/libSDL3_image.a \
	$(PLAYER_ROOT)/vendor/sdl3/lib/web-wasm/libSDL3.a \
	$(PLAYER_ROOT)/vendor/sdl3/lib/web-wasm/libfreetype.a

WEB_CXX_OBJ = $(patsubst $(PLAYER_ROOT)/%.cpp,$(WEB_BUILD)/%.o,$(WEB_CXX_SRC))
WEB_C_OBJ   = $(patsubst $(PLAYER_ROOT)/%.c,$(WEB_BUILD)/%.o,$(C_SRC))
WEB_OBJS    = $(WEB_CXX_OBJ) $(WEB_C_OBJ)

web: $(WEB_DIST)/player.js

$(WEB_DIST)/player.js: $(WEB_OBJS) $(WEB_DIR)/index.html $(WEB_DIR)/durable-state.js
	@mkdir -p $(WEB_DIST)
	$(EMCC) $(WEB_CXXFLAGS) $(WEB_OBJS) $(WEB_SDL_LIBS) $(WEB_LINK_FLAGS) \
	    -o $@
	cp $(WEB_DIR)/index.html $(WEB_DIST)/index.html
	@echo "built $(WEB_DIST)/{player.js,player.wasm,index.html} (browser glass)"

$(WEB_BUILD)/%.o: $(PLAYER_ROOT)/%.cpp
	@mkdir -p $(dir $@)
	$(EMCC) $(WEB_CXXFLAGS) $(INCLUDES) $(WEB_DEFS) -c $< -o $@

$(WEB_BUILD)/%.o: $(PLAYER_ROOT)/%.c
	@mkdir -p $(dir $@)
	$(EMCC_C) $(WEB_CFLAGS) $(INCLUDES) $(WEB_DEFS) $(if $(filter $(OPUS_DIR)/%,$<),$(OPUS_CFLAGS)) -c $< -o $@

# Wire layout oracle under wasm (🎯T101.1): same struct sizes as native.
check-wire-web: tools/check-wire-layout.cpp include/wire/Protocol.h
	@mkdir -p $(WEB_BUILD)
	$(EMCC) -std=c++20 -O1 $(INCLUDES) $(WEB_DEFS) -sENVIRONMENT=node \
	    tools/check-wire-layout.cpp -o $(WEB_BUILD)/check-wire-layout.js
	node $(WEB_BUILD)/check-wire-layout.js

# Wire layout oracle (magics + struct sizes). No ge checkout required.
check-wire: tools/check-wire-layout.cpp include/wire/Protocol.h
	@mkdir -p $(BUILD_DIR)
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) tools/check-wire-layout.cpp -o $(BUILD_DIR)/check-wire-layout
	$(BUILD_DIR)/check-wire-layout

# Stream performance attribution oracle (ge 🎯T220): classifier, clock
# offset, per-second accumulator. Pure logic; no SDL or GPU.
check-perf: tools/check-perf.cpp src/PerfMeter.cpp include/player/PerfMeter.h include/wire/Protocol.h
	@mkdir -p $(BUILD_DIR)
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) tools/check-perf.cpp src/PerfMeter.cpp \
	    -o $(BUILD_DIR)/check-perf
	$(BUILD_DIR)/check-perf

# Pigeon fragment framing (🎯T265): the C++ framer against the vector the
# Go test reads. No pigeon or ngtcp2.
check-pigeon-framing: tools/check-pigeon-framing.cpp src/PigeonFraming.cpp \
		include/player/PigeonFraming.h \
		$(SPYDER_ROOT)/internal/pigeonback/testdata/pigeon-framing.txt
	@mkdir -p $(BUILD_DIR)
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) tools/check-pigeon-framing.cpp \
	    src/PigeonFraming.cpp -o $(BUILD_DIR)/check-pigeon-framing
	$(BUILD_DIR)/check-pigeon-framing \
	    $(SPYDER_ROOT)/internal/pigeonback/testdata/pigeon-framing.txt

# ge 🎯T218 audio playout schedule: late drops, re-lag, trim, sync target.
check-audio-playout: tools/check-audio-playout.cpp src/AudioPlayout.cpp \
		include/player/AudioPlayout.h
	@mkdir -p $(BUILD_DIR)
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) tools/check-audio-playout.cpp src/AudioPlayout.cpp \
	    -o $(BUILD_DIR)/check-audio-playout
	$(BUILD_DIR)/check-audio-playout

# iOS player variants: orientation lists, bundle ids, icons, and
# UIRequiresFullScreen (iPadOS ignores the orientation list without it).
check-ios-variants:
	./ios/check-player-variants.sh

# 🎯T219.1 SP2Q rate gate + session gating (glass side).
check-motion: tools/check-motion.cpp src/MotionStream.cpp src/MotionStream.h \
		src/Attitude_stub.cpp include/wire/Protocol.h
	@mkdir -p $(BUILD_DIR)
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) tools/check-motion.cpp src/MotionStream.cpp \
	    src/Attitude_stub.cpp -o $(BUILD_DIR)/check-motion
	$(BUILD_DIR)/check-motion

# 🎯T270 the player ignores SIGPIPE: a refused socket write is an error, not
# a silent death (iOS Local Network prompt + pigeon's LAN dial).
check-sigpipe: tools/check-sigpipe.cpp src/Signal.cpp include/player/Signal.h
	@mkdir -p $(BUILD_DIR)
	$(CXX) -std=c++20 -O2 $(INCLUDES) $(DEFS) tools/check-sigpipe.cpp src/Signal.cpp \
	    -o $(BUILD_DIR)/check-sigpipe
	$(BUILD_DIR)/check-sigpipe

# Replay through sokol's validating dummy backend, with no window or device.
.PHONY: check-replay
check-replay: $(BUILD_DIR)/vendor/src/lz4.o
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) tools/check-replay.cpp \
	    src/SokolReplay.cpp src/CmdStream.cpp src/CmdStreamSg.cpp $< -o $(BUILD_DIR)/check-replay
	$(BUILD_DIR)/check-replay

# Blob codec + durable cache oracle (ge 🎯T204.9 / 🎯T128.5).
check-blobstore: tools/check-blobstore.cpp src/BlobStore.cpp src/CmdStream.cpp \
		include/player/BlobStore.h include/player/CmdStream.h include/wire/Protocol.h \
		$(BUILD_DIR)/vendor/src/lz4.o
	@mkdir -p $(BUILD_DIR)
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) tools/check-blobstore.cpp src/BlobStore.cpp \
	    src/CmdStream.cpp $(BUILD_DIR)/vendor/src/lz4.o $(SDL_LIBS) $(FRAMEWORKS) \
	    -o $(BUILD_DIR)/check-blobstore
	$(BUILD_DIR)/check-blobstore

$(PLAYER): $(OBJS)
	@mkdir -p $(dir $@)
	@test -f $(PLAYER_ROOT)/vendor/sdl3/lib/macos-arm64/libSDL3.a || { \
	  echo "error: missing vendored SDL under player/vendor/sdl3"; exit 1; }
	$(CXX) $(CXXFLAGS) $^ $(SDL_LIBS) $(PIGEON_LIBS) $(FRAMEWORKS) -o $@
	@echo "built $@ (spyder player — protocol-only to ge servers)"

$(BUILD_DIR)/%.o: $(PLAYER_ROOT)/%.cpp
	@mkdir -p $(dir $@)
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) -MMD -MP -c $< -o $@

$(BUILD_DIR)/%.o: $(PLAYER_ROOT)/%.mm
	@mkdir -p $(dir $@)
	$(CXX) $(CXXFLAGS) $(INCLUDES) $(DEFS) -MMD -MP -c $< -o $@

$(BUILD_DIR)/%.o: $(PLAYER_ROOT)/%.c
	@mkdir -p $(dir $@)
	$(CC) $(CFLAGS) $(INCLUDES) $(DEFS) $(if $(filter $(OPUS_DIR)/%,$<),$(OPUS_CFLAGS)) -MMD -MP -c $< -o $@

-include $(OBJS:.o=.d)

clean:
	rm -rf $(BUILD_DIR) $(PLAYER)
