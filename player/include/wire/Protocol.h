#pragma once

#include <player/Linalg.h>

#include <SDL3/SDL_video.h>

#include <bit>
#include <cstdint>
#include <cstddef>

static_assert(std::endian::native == std::endian::little, "Little-endian required");

// Wire protocol for the streaming dev mode (H.264 baseline + command-stream rung).
// The server either encodes H.264 (SP2V) or serialises a sokol command stream
// (SP2S); the player decodes/replays and forwards SDL input over the same
// spyder-brokered WebSocket. Rung negotiation is end-to-end (see DeviceInfo
// capabilities + SessionConfig.transport); the relay is magic-agnostic.
//
// The Dawn wire protocol that previously lived here has been removed along
// with the rest of the Dawn/WebGPU dependency.
namespace wire {

// Magic numbers for message type identification (ASCII: "SP2x")
constexpr uint32_t kDeviceInfoMagic     = 0x53503244;  // "SP2D" — player → relay: player dimensions/class
constexpr uint32_t kSdlEventMagic       = 0x53503249;  // "SP2I" — player → server: SDL input event
constexpr uint32_t kSessionEndMagic     = 0x5350324D;  // "SP2M" — relay → player: server disconnected
constexpr uint32_t kServerAssignedMagic = 0x5350324E;  // "SP2N" — relay → player: assigned server name
constexpr uint32_t kCommandStreamMagic  = 0x53503253;  // "SP2S" — server → player: cmdstream ops (T128)
constexpr uint32_t kSqlpipeMsgMagic     = 0x53503254;  // "SP2T" — bidirectional sqlpipe messages
constexpr uint32_t kVideoStreamMagic    = 0x53503256;  // "SP2V" — server → relay: H.264 NALs
constexpr uint32_t kStreamStartMagic    = 0x53503257;  // "SP2W" — relay → player: start streaming
constexpr uint32_t kStreamStopMagic     = 0x53503258;  // "SP2X" — relay → player: stop streaming
constexpr uint32_t kSafeAreaMagic       = 0x53503245;  // "SP2E" — player → server: safe area update
constexpr uint32_t kLifecycleMagic      = 0x5350324C;  // "SP2L" — player → server: viewer lifecycle
constexpr uint32_t kAspectLockMagic     = 0x53503260;  // "SP2`" — server → player: lock aspect ratio
constexpr uint32_t kSessionConfigMagic  = 0x53503243;  // "SP2C" — server → player: session requirements
constexpr uint32_t kArmStateMagic       = 0x53503241;  // "SP2A" — server → primary glass: AccelSynth arm state (🎯T158)
constexpr uint32_t kFrameMetaMagic      = 0x53503246;  // "SP2F" — server → player: per-frame emit metadata (🎯T159)
constexpr uint32_t kPlayerCapsMagic     = 0x5350324B;  // "SP2K" — player → server: graphics/transport capability record (🎯T128.9.1)
constexpr uint32_t kBlobInventoryMagic  = 0x53503248;  // "SP2H" — player → server: content hashes the player's durable cache holds (🎯T204.9)
constexpr uint32_t kBlobResendMagic     = 0x53503252;  // "SP2R" — player → server: BlobRef misses to resend (🎯T204.9)
constexpr uint32_t kPerfReportMagic     = 0x5350325A;  // "SP2Z" — server → player: per-second production stats + clock echo (🎯T220)
constexpr uint32_t kPerfPingMagic       = 0x5350327A;  // "SP2z" — player → server: clock-offset probe (🎯T220)
constexpr uint32_t kAudioMagic          = 0x5350324F;  // "SP2O" — server → player: game audio stream (🎯T218)
constexpr uint32_t kMotionSampleMagic   = 0x53503251;  // "SP2Q" — player → server: gyroscope / attitude sample (🎯T219.1)
constexpr uint32_t kGlassEffectMagic      = 0x53503255;  // "SP2U" — server → player: device effect request (🎯T219.2/.5)
constexpr uint32_t kGlassEffectReplyMagic = 0x53503275;  // "SP2u" — player → server: device effect reply (🎯T219.5)
constexpr uint32_t kTextInputControlMagic = 0x5350324A;  // "SP2J" — server → player: text-input start/stop + area + keyboard hints (🎯T219.3)
constexpr uint32_t kTextInputEventMagic   = 0x5350326A;  // "SP2j" — player → server: committed / composition text (🎯T219.3)
constexpr uint32_t kIapRequestMagic     = 0x53503250;  // "SP2P" — server → primary glass: IAP buy / restore / cancel (🎯T219.4)
constexpr uint32_t kIapResultMagic      = 0x53503270;  // "SP2p" — primary glass → server: IAP result for a request id (🎯T219.4)

// 🎯T158: server → primary glass. The server owns AccelSynth and its arm
// policy; the glass follows this signal for relative-mouse delivery only
// (no tilt semantics on the glass). Sent on transitions, primary seat only.
struct ArmState {
    uint32_t magic = kArmStateMagic;
    uint8_t  armed = 0;   // 1 = synth armed for this seat's gesture
    uint8_t  _pad[3] = {};
};

// 🎯T159: server → player, immediately before each cmdstream frame on the
// same ordered stream. serverUs is unix-epoch microseconds at emit; the
// glass logs (seq, serverUs, presentUs) for absolute end-to-end latency.
// Same-host runs (loopback oracle) share a clock and check a documented
// tolerance; cross-device runs are informative (NTP skew applies).
struct FrameMeta {
    uint32_t magic = kFrameMetaMagic;
    uint32_t seq = 0;       // cmdstream frame sequence this precedes
    uint64_t serverUs = 0;  // emit time, unix epoch microseconds
};

// v7: DeviceInfo.capabilities + SessionConfig.transport (command-stream ladder).
// v8: dual safe rects on DeviceInfo / SafeAreaUpdate (draw vs ui).
// v9: SP2A arm-state (delivery plumbing) + SP2F frame metadata (latency
//     telemetry). Both optional: pre-v9 peers simply never see/send them.
// v10: SP2K PlayerCapabilities (transports, sokol backend, shader formats,
//      texture formats; 🎯T128.9.1).
// v11: PlayerCapabilities v2 (streamFeatures), SP2S BlobEx / BlobChunkEx
//      (LZ4-compressed blob bodies + persist hint), SP2H blob inventory,
//      SP2R blob resend request (🎯T204.9). All gated on streamFeatures:
//      a server never emits BlobEx to, nor expects SP2H/SP2R from, a player
//      that did not advertise the matching bit.
// v12: device-facing effects act on the glass, plus performance attribution.
//      Every addition is gated on a PlayerCapabilities.streamFeatures bit, so
//      a v11 player never receives, and a v11 server is never sent, any of it:
//      - SP2Z PerfReport (server → player, ~1 Hz and in reply to SP2z) and
//        SP2z PerfPing (player → server), kStreamFeatPerfReport (🎯T220). The
//        player pings only after it has received an SP2Z.
//      - SP2O game audio: AudioPacketHeader carrying an Opus stream or its
//        AudioStreamConfig record, server → player, kStreamFeatAudio (🎯T218).
//      - Motion sensors (🎯T219.1): SessionConfig.sensors gains
//        kSensorGyroscope / kSensorAttitude and SessionConfig grows a
//        trailing motionHz (players tolerate the 8-byte v11 record). A player
//        that advertises kStreamFeatMotion sends SP2Q MotionSample at that
//        rate while the server asks for gyro or attitude; the server ignores
//        SP2Q from a player that did not advertise the bit.
//      - Glass effects (🎯T219.2 / 🎯T219.5): SP2U device-effect requests
//        (haptic, open-url, share, clipboard set / get, review prompt) and
//        SP2u replies (clipboard text), kStreamFeatGlassEffects.
//      - Text input (🎯T219.3): SP2J text-input control (start/stop, input
//        area, keyboard hints) and SP2j text events (committed UTF-8 text,
//        composition text with cursor), kStreamFeatTextInput. A player sends
//        SP2j only after an SP2J has started text input.
//      - In-app purchase confirmed on the glass (🎯T219.4): SP2P IapRequest
//        (server → primary glass) and SP2p IapResult (glass → server),
//        kStreamFeatIap. Without the bit the server's ge::iap::buy fails.
//      - Frame pacing to the glass (🎯T224): SP2z PerfPing v2 grows trailing
//        pacing fields (display refresh, presented / shed / arrived since the
//        previous ping). Older readers ignore them; a v1 ping reads them as 0.
constexpr uint16_t kProtocolVersion = 12;
constexpr size_t   kMaxMessageSize = 512 * 1024 * 1024;  // 512MB (matches ged/bridge.go)

// DeviceInfo.capabilities bits (player → server).
constexpr uint8_t kCapCommandStream    = 1u << 0;  // player can replay SP2S
constexpr uint8_t kCapDualSafe         = 1u << 1;  // drawSafe* fields present and meaningful
constexpr uint8_t kCapHasAccelerometer = 1u << 2;  // glass has a real accelerometer (sensor authority)
constexpr uint8_t kCapH264             = 1u << 3;  // player can decode SP2V (WebCodecs / VT / MediaCodec / FFmpeg)

// PlayerCapabilities.transports bitmask (v1+, 🎯T128.9.1).
constexpr uint32_t kTransportBitH264          = 1u << 0;
constexpr uint32_t kTransportBitCommandStream = 1u << 1;
constexpr uint32_t kTransportBitHevc          = 1u << 2;

// PlayerCapabilities.sokolBackend (wire-stable enum; never renumber).
constexpr uint8_t kSokolBackendNone           = 0;
constexpr uint8_t kSokolBackendMetalMacOS     = 1;
constexpr uint8_t kSokolBackendMetalIOS       = 2;
constexpr uint8_t kSokolBackendMetalSimulator = 3;
constexpr uint8_t kSokolBackendVulkan         = 4;
constexpr uint8_t kSokolBackendGles3          = 5;
constexpr uint8_t kSokolBackendWebGL2         = 6;
constexpr uint8_t kSokolBackendWebGPU         = 7;

// PlayerCapabilities.shaderFormats bitmask (sokol-shdc languages accepted).
constexpr uint32_t kShaderFmtMetalMacOS     = 1u << 0;
constexpr uint32_t kShaderFmtMetalIOS       = 1u << 1;
constexpr uint32_t kShaderFmtMetalSimulator = 1u << 2;
constexpr uint32_t kShaderFmtSpirvVk        = 1u << 3;
constexpr uint32_t kShaderFmtGlsl300Es      = 1u << 4;
constexpr uint32_t kShaderFmtWgsl           = 1u << 5;
constexpr uint32_t kShaderFmtGlsl410        = 1u << 6;

// PlayerCapabilities.textureFormats bitmask (sampleable compressed formats;
// 0 = RGBA8/uncompressed only).
constexpr uint32_t kTexFmtNone  = 0;
constexpr uint32_t kTexFmtAstc  = 1u << 0;  // ASTC 4x4 RGBA
constexpr uint32_t kTexFmtEtc2  = 1u << 1;  // ETC2 RGBA8
constexpr uint32_t kTexFmtEacR11 = 1u << 2; // EAC R11 (TilePyramid SDF)
// ASTC 5x5 through 12x12, LDR, RGBA and sRGB (sokol SG_PIXELFORMAT_ASTC_5x4
// … _12x12): every one sampleable on this glass. Players without it abort on
// those sokol enums, so a server sends them only when this bit is set
// (ge 🎯T240).
constexpr uint32_t kTexFmtAstcLarge = 1u << 3;

// PlayerCapabilities.streamFeatures bitmask (caps v2+, 🎯T204.9).
// Player decodes SP2S Op::BlobEx / Op::BlobChunkEx (LZ4 bodies, flags byte).
constexpr uint32_t kStreamFeatCompressedBlobs = 1u << 0;
// Player sends SP2H BlobInventory record(s) right after SP2K; the last one
// carries kBlobInventoryFinal. The server holds the first frame for it.
constexpr uint32_t kStreamFeatBlobInventory   = 1u << 1;
// Player sends SP2R on a BlobRef cache miss; the server forgets those hashes
// and re-emits a cold frame (full bodies for the forgotten hashes).
constexpr uint32_t kStreamFeatBlobResend      = 1u << 2;
// Player plays SP2O game audio (🎯T218). A server sends SP2O only to a
// player that advertised this bit; a server build never plays audio on its
// own host either way.
constexpr uint32_t kStreamFeatAudio           = 1u << 3;
// 🎯T219.1: player sends SP2Q MotionSample (gyroscope rate + fused attitude)
// when SessionConfig.sensors asks for kSensorGyroscope or kSensorAttitude.
constexpr uint32_t kStreamFeatMotion          = 1u << 4;
// Player performs SP2U glass effects (haptics, open-url, share, clipboard,
// review prompt) on its own device and answers clipboard reads with SP2u
// (🎯T219.2 / 🎯T219.5). A server never sends SP2U to a player without it;
// the effect is dropped there, never performed on the server host.
constexpr uint32_t kStreamFeatGlassEffects    = 1u << 5;
// Player shows / hides its on-screen keyboard on SP2J and returns typed text
// as SP2j (🎯T219.3). SDL text events carry string pointers, so they never
// ride SP2I.
constexpr uint32_t kStreamFeatTextInput       = 1u << 6;
// 🎯T219.4: player shows a simulated purchase sheet for SP2P and answers
// with SP2p. Without it the server's ge::iap::buy fails (never grants).
constexpr uint32_t kStreamFeatIap             = 1u << 7;
// Player wants SP2Z PerfReport records and answers them with SP2z pings
// (🎯T220).
constexpr uint32_t kStreamFeatPerfReport      = 1u << 8;

// v2 adds streamFeatures (🎯T204.9).
constexpr uint16_t kPlayerCapsVersion = 2;

// Sent by player immediately after DeviceInfo (🎯T128.9.1).
// Versioned, trivially copyable; server tolerates short/older payloads and
// treats a missing record as H.264-only.
struct PlayerCapabilities {
    uint32_t magic = kPlayerCapsMagic;
    uint16_t version = kPlayerCapsVersion;
    uint8_t  sokolBackend = kSokolBackendNone;  // kSokolBackend*
    uint8_t  _pad = 0;
    uint32_t transports = 0;      // kTransportBit*
    uint32_t shaderFormats = 0;   // kShaderFmt*
    uint32_t textureFormats = 0;  // kTexFmt*
    // v2+: kStreamFeat*. A v1 record (20 bytes) parses as 0.
    uint32_t streamFeatures = 0;
};

// ── Durable blob cache handshake (🎯T204.9) ──────────────────────────
//
// SP2H (player → server, after SP2K): the 16-byte content hashes
// (cmdstream::Hash, over the UNCOMPRESSED body) the player can supply
// from its durable cache. Payload = BlobInventoryHeader + count × 16 bytes.
// A large inventory spans several messages; the last has kBlobInventoryFinal.
// An empty cache sends one final record with count 0. The server treats the
// listed hashes as already held, so it sends BlobRef instead of the body.
constexpr uint16_t kBlobInventoryVersion = 1;
constexpr uint16_t kBlobInventoryFinal = 1u << 0;
constexpr uint32_t kMaxInventoryHashesPerMessage = 65536;  // 1 MB of hashes

struct BlobInventoryHeader {
    uint32_t magic = kBlobInventoryMagic;
    uint16_t version = kBlobInventoryVersion;
    uint16_t flags = 0;      // kBlobInventory*
    uint32_t count = 0;      // hashes following this header
};

// SP2R (player → server): hashes a BlobRef named that the player could not
// supply (evicted, lost, corrupt). The server drops them from its held set
// and forces a cold frame, which re-sends their bodies.
constexpr uint16_t kBlobResendVersion = 1;
constexpr uint32_t kMaxResendHashesPerMessage = 4096;

struct BlobResendHeader {
    uint32_t magic = kBlobResendMagic;
    uint16_t version = kBlobResendVersion;
    uint16_t _pad = 0;
    uint32_t count = 0;      // hashes following this header
};

// ── Stream performance attribution (🎯T220) ──────────────────────────
//
// SP2Z (server → player): the server's own production over its last
// completed window (about one second), so the glass can tell a slow server
// from a slow network or a slow player. Sent once per window to every wire
// that advertised kStreamFeatPerfReport, and again straight after each SP2z
// ping with the echo fields filled (kPerfReportEcho), which gives the player
// an NTP-style clock-offset sample: with t0 = echoPlayerUs, t1 =
// serverRecvUs, t2 = serverSendUs and t3 = the player's arrival time,
// offset(server - player) = ((t1 - t0) + (t2 - t3)) / 2 and
// rtt = (t3 - t0) - (t2 - t1); the offset error is at most rtt / 2.
// All absolute times are unix-epoch microseconds (system clock), the same
// clock as FrameMeta.serverUs. Durations are microseconds. Readers tolerate
// short or older payloads: missing trailing fields read as 0.
constexpr uint16_t kPerfReportVersion = 1;
constexpr uint16_t kPerfReportEcho = 1u << 0;  // echo* / serverRecvUs valid

struct PerfReport {
    uint32_t magic = kPerfReportMagic;
    uint16_t version = kPerfReportVersion;
    uint16_t flags = 0;            // kPerfReport*
    uint64_t echoPlayerUs = 0;     // SP2z.playerUs being answered (t0)
    uint64_t serverRecvUs = 0;     // server clock when that ping was read (t1)
    uint64_t serverSendUs = 0;     // server clock when this record was sent (t2)
    uint32_t windowUs = 0;         // length of the production window below
    uint32_t framesProduced = 0;   // frames emitted in the window
    uint32_t produceUsAvg = 0;     // frame begin → payload serialised (render + capture)
    uint32_t produceUsMax = 0;
    uint32_t sendUsAvg = 0;        // time blocked writing a frame to the wire
    uint32_t sendUsMax = 0;
    uint32_t intervalUsMax = 0;    // longest gap between successive frame begins
    uint32_t bytesAvg = 0;         // wire bytes per frame (SP2F + SP2S)
    uint32_t lastSeq = 0;          // seq of the window's last frame
    uint32_t throttleUs = 0;       // deliberate per-frame delay (GE_PERF_THROTTLE_MS)
};

// SP2z (player → server): clock-offset probe. The server answers at once
// with an SP2Z carrying kPerfReportEcho.
//
// v2 (🎯T224) adds the glass's pacing report: its display refresh and what
// it did with the frames that arrived since its previous ping. The server
// paces the session's frame production to it (src/bridge/GlassPace.h), so it
// stops producing frames the glass sheds unseen. A v1 ping (16 bytes) parses
// with these fields 0, which the server reads as "no report".
constexpr uint16_t kPerfPingVersion = 2;

struct PerfPing {
    uint32_t magic = kPerfPingMagic;
    uint16_t version = kPerfPingVersion;
    uint16_t _pad = 0;
    uint64_t playerUs = 0;         // player clock at send (unix epoch µs)
    // v2+ (🎯T224):
    uint32_t displayMilliHz = 0;   // glass display refresh, mHz (0 = unknown)
    uint32_t paceWindowUs = 0;     // span the three counts cover (0 = no report)
    uint16_t presented = 0;        // new frames presented in the span
    uint16_t shed = 0;             // frames applied without drawing (a newer one waited)
    uint16_t arrived = 0;          // frames that arrived off the wire
    uint16_t _pacePad = 0;
};

// ── Game audio (🎯T218) ─────────────────────────────────────────────
//
// SP2O (server → player, only to a player that advertised
// kStreamFeatAudio). One message = AudioPacketHeader + payloadBytes, the
// payload starting at headerBytes (so later versions can grow the header).
//   kind == kAudioKindConfig — payload is an AudioStreamConfig. Sent before
//       the first data packet on a wire and whenever the format changes.
//   kind == kAudioKindOpus   — payload is one Opus packet holding
//       config.frameSamples samples per channel.
// Timing: samplePos counts samples per channel since the stream began; the
// server emits every block (silence included) while it streams, so packets
// are gap-free and samplePos only jumps after kAudioFlagDiscontinuity.
// serverUs is the unix-epoch microsecond of the block's first sample on the
// server's real-time mix schedule (serverUs and samplePos advance together)
// — the same clock as FrameMeta.serverUs, so the glass can play each block
// in step with the frames emitted at that time.
// frameSeq is the newest cmdstream frame seq emitted when the block was
// mixed (0 before the first frame or under H.264).
constexpr uint16_t kAudioVersion = 1;
constexpr uint8_t  kAudioKindConfig = 1;
constexpr uint8_t  kAudioKindOpus   = 2;
// Stream (re)started or samples were lost: reset the decoder and rebuffer.
constexpr uint8_t  kAudioFlagDiscontinuity = 1u << 0;
constexpr uint8_t  kAudioCodecOpus = 1;

struct AudioPacketHeader {
    uint32_t magic = kAudioMagic;
    uint16_t version = kAudioVersion;
    uint16_t headerBytes = 40;  // sizeof(AudioPacketHeader) for v1
    uint8_t  kind = 0;          // kAudioKind*
    uint8_t  flags = 0;         // kAudioFlag*
    uint16_t _pad = 0;
    uint32_t seq = 0;           // per-stream packet counter
    uint64_t samplePos = 0;     // first sample, per channel, since stream start
    uint64_t serverUs = 0;      // mix time of the first sample, unix epoch µs
    uint32_t frameSeq = 0;      // newest frame seq emitted at mix time
    uint32_t payloadBytes = 0;  // codec bytes following the header
};

struct AudioStreamConfig {
    uint8_t  codec = kAudioCodecOpus;  // kAudioCodec*
    uint8_t  channels = 2;
    uint16_t frameSamples = 480;       // per channel per data packet
    uint32_t sampleRate = 48000;
    uint32_t bitrate = 0;              // bits/s, informative
};

// ── Motion samples (🎯T219.1) ────────────────────────────────────────
//
// SP2Q (player → server, only from a player that advertised
// kStreamFeatMotion, only while SessionConfig.sensors asks for gyroscope or
// attitude): one sample of the glass's motion sensors, at most
// SessionConfig.motionHz per second. Values are in the device-hardware frame
// (SDL sensor convention); `orientation` is the glass's live
// SDL_DisplayOrientation, so the server frames them exactly as a direct host
// on that device would. Readers tolerate short (older) and long (newer)
// payloads; a field the payload does not cover reads as absent.
constexpr uint16_t kMotionSampleVersion = 1;
constexpr uint8_t  kMotionHasGyro     = 1u << 0;  // gyro[] valid (rad/s)
constexpr uint8_t  kMotionHasAttitude = 1u << 1;  // attitude[] valid (unit quaternion)

struct MotionSample {
    uint32_t magic = kMotionSampleMagic;
    uint16_t version = kMotionSampleVersion;
    uint8_t  flags = 0;          // kMotionHas*
    uint8_t  orientation = 0;    // live SDL_DisplayOrientation of the glass
    uint64_t timestampNs = 0;    // glass monotonic clock (informative)
    float    gyro[3] = {0.f, 0.f, 0.f};          // rad/s, device frame
    float    attitude[4] = {0.f, 0.f, 0.f, 1.f}; // x, y, z, w; device frame
    uint32_t _reserved = 0;
};

// ── Glass effects (🎯T219.2 / 🎯T219.5) ──────────────────────────────
//
// SP2U (server → player): one fire-and-forget device effect for the glass.
// Payload = GlassEffect + textLen UTF-8 bytes + urlLen UTF-8 bytes. Strings
// start at headerBytes, so a newer peer may grow the header; a reader needs
// at least the v1 header (24 bytes) and ignores unknown kinds.
//   haptic         style = kGlassHaptic*; no strings
//   open-url       url
//   share          text and/or url (share sheet / chooser on the glass)
//   clipboard-set  text
//   clipboard-get  requestId != 0; the player answers with SP2u
//   review-prompt  no strings (store review sheet, or a labelled stand-in)
// SP2u (player → server): GlassEffectReply + textLen UTF-8 bytes. Only
// clipboard-get is answered today; status says whether text is meaningful.
constexpr uint16_t kGlassEffectVersion = 1;
constexpr uint16_t kGlassEffectReplyVersion = 1;
constexpr uint32_t kMaxGlassEffectTextBytes = 1024 * 1024;  // per string

// GlassEffect.kind (wire-stable; never renumber).
constexpr uint8_t kGlassEffectHaptic       = 1;
constexpr uint8_t kGlassEffectOpenUrl      = 2;
constexpr uint8_t kGlassEffectShare        = 3;
constexpr uint8_t kGlassEffectClipboardSet = 4;
constexpr uint8_t kGlassEffectClipboardGet = 5;
constexpr uint8_t kGlassEffectReviewPrompt = 6;

// GlassEffect.style for kGlassEffectHaptic (wire-stable; never renumber).
constexpr uint8_t kGlassHapticImpactLight   = 1;
constexpr uint8_t kGlassHapticImpactMedium  = 2;
constexpr uint8_t kGlassHapticImpactHeavy   = 3;
constexpr uint8_t kGlassHapticImpactSoft    = 4;
constexpr uint8_t kGlassHapticImpactRigid   = 5;
constexpr uint8_t kGlassHapticNotifySuccess = 6;
constexpr uint8_t kGlassHapticNotifyWarning = 7;
constexpr uint8_t kGlassHapticNotifyError   = 8;
constexpr uint8_t kGlassHapticSelection     = 9;

// GlassEffectReply.status.
constexpr uint8_t kGlassReplyOk          = 0;  // text is the glass's clipboard
constexpr uint8_t kGlassReplyEmpty       = 1;  // glass clipboard holds no text
constexpr uint8_t kGlassReplyUnavailable = 2;  // glass could not read it

struct GlassEffect {
    uint32_t magic = kGlassEffectMagic;
    uint16_t version = kGlassEffectVersion;
    uint16_t headerBytes = 24;  // strings start here (sizeof v1 header)
    uint8_t  kind = 0;          // kGlassEffect*
    uint8_t  style = 0;         // kGlassHaptic* for haptics, else 0
    uint16_t _pad = 0;
    uint32_t requestId = 0;     // non-zero when a reply is expected
    uint32_t textLen = 0;       // UTF-8 bytes of text after the header
    uint32_t urlLen = 0;        // UTF-8 bytes of url after the text
};

struct GlassEffectReply {
    uint32_t magic = kGlassEffectReplyMagic;
    uint16_t version = kGlassEffectReplyVersion;
    uint16_t headerBytes = 20;  // text starts here (sizeof v1 header)
    uint8_t  kind = 0;          // the request's kGlassEffect*
    uint8_t  status = 0;        // kGlassReply*
    uint16_t _pad = 0;
    uint32_t requestId = 0;     // echoes GlassEffect.requestId
    uint32_t textLen = 0;       // UTF-8 bytes of text after the header
};

// ── Text input (🎯T219.3) ────────────────────────────────────────────
//
// SP2J (server → player, primary seat, only to a player that advertised
// kStreamFeatTextInput): the game's text-input state. Sent whenever it
// changes (SDL_StartTextInput / SDL_StopTextInput / SDL_SetTextInputArea on
// the server window, or ge::textinput) and again when a glass (re)takes the
// seat while input is active. The player starts or stops SDL text input on
// its own window, which shows or hides the device keyboard.
//   area*   — the input field, normalised to the game's full surface
//             (0..1, the same space as SDL finger coordinates); the player
//             maps it onto its window. Meaningful only with kTextInputHasArea.
//   cursor  — SDL_SetTextInputArea cursor offset from areaX, normalised to
//             the surface width like areaX.
// Readers tolerate short (older) and long (newer) records; absent fields
// read as defaults.
constexpr uint16_t kTextInputControlVersion = 1;
constexpr uint8_t  kTextInputActive      = 1u << 0;  // keyboard up / text input on
constexpr uint8_t  kTextInputAutocorrect = 1u << 1;  // SDL_PROP_TEXTINPUT_AUTOCORRECT_BOOLEAN
constexpr uint8_t  kTextInputMultiline   = 1u << 2;  // SDL_PROP_TEXTINPUT_MULTILINE_BOOLEAN
constexpr uint8_t  kTextInputHasArea     = 1u << 3;  // area* valid

struct TextInputControl {
    uint32_t magic = kTextInputControlMagic;
    uint16_t version = kTextInputControlVersion;
    uint8_t  flags = 0;           // kTextInput*
    uint8_t  inputType = 0;       // SDL_TextInputType (SDL_TEXTINPUT_TYPE_TEXT = 0)
    uint8_t  capitalization = 0;  // SDL_Capitalization
    uint8_t  _pad[3] = {};
    float    areaX = 0.f, areaY = 0.f, areaW = 0.f, areaH = 0.f;
    float    cursor = 0.f;
};

// SP2j (player → server, only after an SP2J started text input): one SDL
// text event from the glass. Payload = TextInputEventHeader + textBytes of
// UTF-8 (no NUL), the text starting at headerBytes so a newer peer may grow
// the header. Unknown kinds are ignored. The server re-creates the event as
// SDL_EVENT_TEXT_INPUT / SDL_EVENT_TEXT_EDITING with its own string storage.
constexpr uint16_t kTextInputEventVersion = 1;
constexpr uint8_t  kTextEventCommit  = 1;  // SDL_EVENT_TEXT_INPUT
constexpr uint8_t  kTextEventEditing = 2;  // SDL_EVENT_TEXT_EDITING (start/length valid)
constexpr uint32_t kMaxTextInputBytes = 64 * 1024;

struct TextInputEventHeader {
    uint32_t magic = kTextInputEventMagic;
    uint16_t version = kTextInputEventVersion;
    uint16_t headerBytes = 20;    // offset of the UTF-8 text in the payload
    uint8_t  kind = 0;            // kTextEvent*
    uint8_t  _pad[3] = {};
    int32_t  start = -1;          // editing: cursor start, -1 = not set
    int32_t  length = -1;         // editing: selection length, -1 = not set
};

// ── In-app purchase on the glass (🎯T219.4) ─────────────────────────
//
// SP2P (server → primary glass): IapRequest + idLen + titleLen + priceLen
// UTF-8 bytes (no terminators), in that order, starting at headerBytes.
//   Buy     — show a clearly labelled simulated purchase sheet (product id,
//             title, price; Buy / Cancel) and answer with one SP2p.
//   Restore — answer with SP2p status Restored listing the product ids this
//             glass has bought for the game (no sheet).
//   Cancel  — the server abandoned requestId: dismiss its sheet, no answer.
// SP2p (glass → server): IapResult + reasonLen UTF-8 bytes, then `count`
// restored ids, each a uint16 length + UTF-8 bytes. Readers skip to
// headerBytes, so a later version may grow either header; a payload shorter
// than its declared lengths is rejected.
constexpr uint16_t kIapVersion = 1;
constexpr uint8_t  kIapKindBuy     = 1;
constexpr uint8_t  kIapKindRestore = 2;
constexpr uint8_t  kIapKindCancel  = 3;
// IapRequest.productType (mirrors ge::iap::Type; wire-stable).
constexpr uint8_t  kIapProductNonConsumable = 0;
constexpr uint8_t  kIapProductConsumable    = 1;
constexpr uint8_t  kIapProductSubscription  = 2;
// IapResult.status
constexpr uint8_t  kIapStatusPurchased = 1;
constexpr uint8_t  kIapStatusCancelled = 2;
constexpr uint8_t  kIapStatusFailed    = 3;
constexpr uint8_t  kIapStatusRestored  = 4;
constexpr uint16_t kIapMaxString   = 1024;  // bytes per id / title / price / reason
constexpr uint16_t kIapMaxRestored = 1024;  // ids per SP2p

struct IapRequest {
    uint32_t magic = kIapRequestMagic;
    uint16_t version = kIapVersion;
    uint8_t  kind = 0;          // kIapKind*
    uint8_t  productType = 0;   // kIapProduct* (Buy only)
    uint32_t requestId = 0;     // server-chosen; echoed by the SP2p answer
    uint16_t idLen = 0;         // local product id (Buy only)
    uint16_t titleLen = 0;
    uint16_t priceLen = 0;      // pre-formatted with currency, e.g. "$0.99"
    uint16_t headerBytes = 0;   // offset of the strings (sizeof at the sender)
};

struct IapResult {
    uint32_t magic = kIapResultMagic;
    uint16_t version = kIapVersion;
    uint8_t  kind = 0;          // echoes the request's kIapKind*
    uint8_t  status = 0;        // kIapStatus*
    uint32_t requestId = 0;
    uint16_t reasonLen = 0;     // Failed: why (UTF-8)
    uint16_t count = 0;         // Restored: product ids following the reason
    uint16_t headerBytes = 0;   // offset of the reason (sizeof at the sender)
    uint16_t _pad = 0;
};

// SessionConfig.transport (server → player): selected rung after intersection.
constexpr uint8_t kTransportH264          = 0;
constexpr uint8_t kTransportCommandStream = 1;

// Sent by player after connecting to the game server (via the stream relay).
//
// Safe rects are in window pixels. Two contracts (🎯T154):
//   safe*     — ui-safe (cutouts + gesture / tappable chrome)
//   drawSafe* — draw-safe (display cutouts only); if drawSafeW==0, draw = ui
// Older peers omit trailing fields; server must tolerate short payloads.
struct DeviceInfo {
    uint32_t magic = kDeviceInfoMagic;
    uint16_t version = kProtocolVersion;
    uint16_t width;           // Device width in pixels
    uint16_t height;          // Device height in pixels
    uint16_t pixelRatio;      // Device pixel ratio (e.g., 3 for retina)
    uint8_t  deviceClass = 0; // 0=unknown, 1=phone, 2=tablet, 3=desktop
    uint8_t  orientation = 0; // SDL_DisplayOrientation value (0-4)
    uint16_t safeX = 0;       // UI-safe left edge in pixels
    uint16_t safeY = 0;       // UI-safe top edge in pixels
    uint16_t safeW = 0;       // UI-safe width (0 = full width)
    uint16_t safeH = 0;       // UI-safe height (0 = full height)
    // v7+: player capability advertisement (kCap*).
    uint8_t  capabilities = 0;
    uint8_t  _capPad[3] = {};
    // v8+: draw-safe (cutouts only). drawSafeW==0 → server uses safe* for both.
    uint16_t drawSafeX = 0;
    uint16_t drawSafeY = 0;
    uint16_t drawSafeW = 0;
    uint16_t drawSafeH = 0;
};

// Safe area update (player → server, sent on orientation / chrome change).
// v8 adds drawSafe*; short payloads leave draw = ui.
struct SafeAreaUpdate {
    uint32_t magic = kSafeAreaMagic;
    uint16_t safeX;       // UI-safe
    uint16_t safeY;
    uint16_t safeW;
    uint16_t safeH;
    uint16_t drawSafeX = 0;
    uint16_t drawSafeY = 0;
    uint16_t drawSafeW = 0;
    uint16_t drawSafeH = 0;
};

// Viewer lifecycle (player → server). 🎯T154: game lifecycle follows the glass.
constexpr uint8_t kLifeForeground   = 1;
constexpr uint8_t kLifeBackground   = 2;
constexpr uint8_t kLifeBackPressed  = 3;
constexpr uint8_t kLifeMemory       = 4;
constexpr uint8_t kLifeAudioLost    = 5;
constexpr uint8_t kLifeAudioGained  = 6;

struct ViewerLifecycle {
    uint32_t magic = kLifecycleMagic;
    uint8_t  kind = 0;       // kLife*
    uint8_t  memoryLevel = 0; // MemoryPressureLevel when kind == kLifeMemory
    uint8_t  _pad[2] = {};
};

// Server → player: lock window aspect ratio. Send 0.0 to unlock.
struct AspectLock {
    uint32_t magic = kAspectLockMagic;
    float ratio;  // width/height (e.g. 0.6948 for 954:1373), 0 = unlock
};

// Server → player: session requirements (sensors, orientation, transport,
// chrome policy).
//
// Handshake order (invariant):
//   1. SessionHostConfig in ge::run is fixed at process start (seed).
//   2. SessionConfig is the first app payload on the wire (server → player).
//   3. Player applies it fully, then measures DeviceInfo once from the
//      configured surface. Safe rects are not computed before step 2/3.
// Mid-session SafeAreaUpdate is for orientation/resize only.
//
// flags (v8+ / 🎯T154): former pad byte. Older peers leave it 0.
struct SessionConfig {
    uint32_t magic = kSessionConfigMagic;
    uint8_t  sensors;       // Bitmask: kSensor*
    uint8_t  orientation;   // kOrientation* value to lock, 0 = no lock
    uint8_t  transport = kTransportH264; // kTransport* selected rung
    uint8_t  flags = 0;     // kSessionFlag*
    // v12+ (🎯T219.1): SP2Q rate the server asks for while sensors include
    // gyroscope or attitude. 0 = player default (kDefaultMotionHz). A v11
    // record is 8 bytes; readers must accept it and treat this as 0.
    uint16_t motionHz = 0;
    uint16_t _motionPad = 0;
};

constexpr uint8_t kSensorAccelerometer = 1;
constexpr uint8_t kSensorGyroscope     = 1u << 1;  // 🎯T219.1 SP2Q gyro (rad/s)
constexpr uint8_t kSensorAttitude      = 1u << 2;  // 🎯T219.1 SP2Q fused attitude
constexpr uint16_t kDefaultMotionHz    = 60;
// Smallest SessionConfig a reader accepts (the v11 record).
constexpr size_t kSessionConfigMinBytes = 8;

// SessionConfig.flags
constexpr uint8_t kSessionFlagImmersive       = 1u << 0; // hide status/nav chrome
constexpr uint8_t kSessionFlagNoScreenSaver   = 1u << 1; // keep display awake

// Orientation constants — assigned from SDL_DisplayOrientation.
//
// As of v0.31.0 (🎯T36) these constants are authoritative — passing
// e.g. `kOrientationPortrait` makes the engine narrow
// `supportedInterfaceOrientations` to portrait at runtime, so iOS
// will rotate the UI to portrait at launch even if the device is held
// in landscape and the plist allows all four orientations. The plist's
// `UISupportedInterfaceOrientations` becomes the fallback (used when
// the consumer hasn't requested a specific lock), not the gate.
//
// On iPadOS 26+ the swizzled `prefersInterfaceOrientationLocked`
// (Apple TN3192) freezes the post-launch orientation against the
// multitasking swivel gesture — same mechanism as before, the
// difference is the SPECIFIC orientation now matches what the
// consumer asked for.
//
// "Either landscape, lock at launch" (the tilt-game case where the
// player flips the device freely) is `kOrientationAnyLandscape`.
// Use it when accelerometer-driven gameplay needs the launch
// orientation to win regardless of left/right.
constexpr uint8_t kOrientationLandscape        = SDL_ORIENTATION_LANDSCAPE;
constexpr uint8_t kOrientationLandscapeFlipped = SDL_ORIENTATION_LANDSCAPE_FLIPPED;
constexpr uint8_t kOrientationPortrait         = SDL_ORIENTATION_PORTRAIT;
constexpr uint8_t kOrientationPortraitFlipped  = SDL_ORIENTATION_PORTRAIT_FLIPPED;
// "Lock at launch to whichever landscape the device is in; reject
// mid-play rotations." Distinct from the specific constants above,
// which force one specific landscape.
constexpr uint8_t kOrientationAnyLandscape     = 0xFE;

// Header for binary wire messages.
struct MessageHeader {
    uint32_t magic;
    uint32_t length;  // Payload length in bytes
};

// Layout oracles — spyder player has a matching client header
// (player/include/wire/Protocol.h). Protocol-only coupling: keep
// magics and sizes identical when either side changes the wire.
static_assert(sizeof(MessageHeader) == 8, "wire MessageHeader is 8 bytes");
static_assert(kVideoStreamMagic == 0x53503256u, "SP2V");
static_assert(kSdlEventMagic == 0x53503249u, "SP2I");
static_assert(sizeof(PlayerCapabilities) == 24, "SP2K v2 is 24 bytes");
static_assert(sizeof(BlobInventoryHeader) == 12, "SP2H header is 12 bytes");
static_assert(sizeof(BlobResendHeader) == 12, "SP2R header is 12 bytes");
static_assert(kBlobInventoryMagic == 0x53503248u, "SP2H");
static_assert(kBlobResendMagic == 0x53503252u, "SP2R");
static_assert(kPerfReportMagic == 0x5350325Au, "SP2Z");
static_assert(kPerfPingMagic == 0x5350327Au, "SP2z");
static_assert(sizeof(PerfReport) == 72, "SP2Z v1 is 72 bytes");
static_assert(sizeof(PerfPing) == 32, "SP2z v2 is 32 bytes (v1: the first 16)");
static_assert(offsetof(PerfPing, displayMilliHz) == 16, "SP2z v2 fields trail v1");
static_assert(kAudioMagic == 0x5350324Fu, "SP2O");
static_assert(sizeof(AudioPacketHeader) == 40, "SP2O v1 header is 40 bytes");
static_assert(sizeof(AudioStreamConfig) == 12, "SP2O config record is 12 bytes");
static_assert(kMotionSampleMagic == 0x53503251u, "SP2Q");
static_assert(sizeof(MotionSample) == 48, "SP2Q v1 is 48 bytes");
static_assert(sizeof(SessionConfig) == 12, "SP2C v12 is 12 bytes");
static_assert(kGlassEffectMagic == 0x53503255u, "SP2U");
static_assert(kGlassEffectReplyMagic == 0x53503275u, "SP2u");
static_assert(sizeof(GlassEffect) == 24, "SP2U v1 header is 24 bytes");
static_assert(sizeof(GlassEffectReply) == 20, "SP2u v1 header is 20 bytes");
static_assert(sizeof(TextInputControl) == 32, "SP2J v1 is 32 bytes");
static_assert(sizeof(TextInputEventHeader) == 20, "SP2j v1 header is 20 bytes");
static_assert(kTextInputControlMagic == 0x5350324Au, "SP2J");
static_assert(kTextInputEventMagic == 0x5350326Au, "SP2j");
static_assert(sizeof(IapRequest) == 20, "SP2P header is 20 bytes");
static_assert(sizeof(IapResult) == 20, "SP2p header is 20 bytes");
static_assert(kIapRequestMagic == 0x53503250u, "SP2P");
static_assert(kIapResultMagic == 0x53503270u, "SP2p");

} // namespace wire
