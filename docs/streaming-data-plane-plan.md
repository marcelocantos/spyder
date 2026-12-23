# T92.2 dev streaming data plane — implementation plan

Status: the relay is a byte pipe. It does not inspect message magic, and it counts opaque frames and bytes (`TestRelay_PipesCommandStreamMagic`). Command-stream (SP2S) is the default rung: the player advertises it, and the server selects it when the capability record, sokol backend, and shader format all match (ge `selectTransportFromCaps`). H.264 (SP2V) remains when that record is missing, H.264 is forced, or the formats do not match. Pigeon is a separate paired path. The HTTP listener stays on loopback (`127.0.0.1:3030`) unless `--addr`, `SPYDER_ADDR`, or an address remembered in `~/.spyder/listen-addr` says otherwise.

The HTTP and WebSocket relay has no authentication, and neither do the ordinary `/mcp` and `/api/v1/` verbs on the same listener: any client that can reach the bind address can use them, on loopback and on a LAN bind alike. The verbs that act as the Mac's owner (run a program, read or write a named file, install an app, write into an agent's thread) ask for the local credential (`X-Spyder-Local-Auth`; see agents-guide.md). While `launch_player` holds an `adb reverse` or usbmux forward, the attached device reaches the device relay only: a separate loopback listener that serves the player's `/ws/wire` route and no REST or MCP. Pigeon players are the exception: they authenticate with their pairing record. Pairing itself is started and confirmed through verbs on this listener; confirming takes the code the player shows, and `auto_confirm` takes the local credential in `~/.spyder/local-auth` (🎯T286). What the listener does check is where a request comes from: Host must name this machine and a browser's Origin must be the daemon's own, so a web page (cross-site or by DNS rebinding) cannot call it (🎯T286). A future production stream is a separate design.

## Architecture (what plugs where)

```
ge server instance ──SP2S command stream──▶ spyder relay ──opaque frames──▶ spyder player
                   ──SP2V H.264──────────▶  (byte pipe)   ──opaque frames──▶ dashboard browser player
(STREAM mode)      ◀──SP2I input─────────                  ◀──── input ────
```

The relay copies each frame either way and does not read the magic (`TestRelay_PipesCommandStreamMagic`). The spyder player replays an SP2S command stream on its GPU and can decode SP2V. The dashboard browser player draws SP2V with WebCodecs and skips every other magic.

## DONE — spyder relay (T91.4), `internal/streamrelay/relay.go`

Implements the stream relay role (formerly ged's), speaking ge's existing brokered wire:
- `GET /ws/server?name=<name>` — server control (JSON sideband)
- `GET /ws/server/wire/<id>` — per-session video wire (binary)
- `GET /stream/player/<name>` — browser player attaches (binary)
- `GET /stream/servers` — JSON list for the dashboard

On player attach: allocate session id → `{"type":"player_attached","session_id":id}`
to the server control socket → server dials the matching wire → pipe frames
wire→player and input player→wire verbatim → `player_detached` on close. Wired
into the daemon mux. Oracle: `relay_test.go` (test-double server+player).
Uses `github.com/coder/websocket`.

## ge WIRE PROTOCOL (mapped — do not re-derive)

Binary messages are `wire::MessageHeader{uint32 magic, uint32 length}` + payload
(`include/ge/Protocol.h`):
- `kVideoStreamMagic` "SP2V" (server→player): header + `uint8 flags`(bit0=keyframe)
  + `uint32 seq` + H.264 bytes. Encoder output is **complete encoded frames**
  (CMSampleBuffer data), VideoToolbox H.264 High profile, low-latency
  (`VideoEncoder_apple.mm`). NOTE: verify Annex-B vs AVCC + whether SPS/PPS ride
  keyframes — the browser `VideoDecoder` config depends on it.
- `kSdlEventMagic` "SP2I" (player→server): header + raw `SDL_Event` struct.
- `kDeviceInfoMagic` "SP2D" (player→server): header + `wire::DeviceInfo`
  {width,height,pixelRatio,deviceClass} — the player tells the server its dims;
  the server renders at `width/2`.
- `kSessionConfigMagic` "SP2C" (server→player): header + `wire::SessionConfig`
  {sensors,orientation}.
- Sideband JSON (server→spyder): `{"type":"hello","name","pid","version"}`;
  spyder→server: `player_attached` / `player_detached` with `session_id`.

Server dials (currently hardcoded `localhost:42069` in
`SessionHost_brokered.mm:65,108`). WebSocket client = `connectWebSocket(host,
port, path, timeoutMs)` → `WsConnection` (sendBinary/sendText/recvBinary/
available/isOpen), `include/ge/WebSocketClient.h`.

## TODO — ge server streaming (the hard core)

The brokered render capture is **stubbed** (`ServerWireBridge.mm`
`submitCaptureBlit`/`readCapturedFrame` are no-ops — the T34 sokol offscreen
readback was never finished). Rather than finish per-session offscreen render,
use the **direct-mirror** path: the DIRECT render already presents each frame,
and `SokolContext::captureNextFrame(sink)` (the primitive `app_screenshot`
uses) delivers RGBA on the game thread. So:

1. **Stream hook (COMMON)** — `src/render/ScreenshotBridge.h` + impl in
   `DirectRenderHost.mm` (where the screenshot-bridge globals live):
   add `setStreamFrameSink(sink)`, `streamActive()`, `deliverStreamFrame(rgba,w,h)`.
   In the swapchain-pass teardown (`DirectRenderHost.mm:472-479`), beside the
   `screenshotArmed()` arm, add `else if (streamActive()) captureNextFrame(deliverStreamFrame)`.
   ⚠ Capture is likely **BGRA** (Metal swapchain), `VideoEncoder::encode` wants
   BGRA — confirm the sink's byte order; the `rgba` param name may be a
   misnomer. Swap only if needed.

2. **StreamClient (BROKERED, new)** — `include/ge/StreamClient.h` +
   `src/stream/StreamClient.mm`; add to `GE_SRC_BROKERED` in
   `tools/ge-sources.mk`. Responsibilities:
   - Background thread: `connectWebSocket(host,port,"/ws/server?name="+name)`;
     send hello; poll sideband for `player_attached` → open
     `/ws/server/wire/<id>`; send `SessionConfig`; loop `recvBinary` for
     `DeviceInfo` (→ set encoder dims) and `SDL_Event` (→ input callback).
   - `pushFrame(rgba,w,h)` (game thread, from `deliverStreamFrame`): lazily
     build `VideoEncoder(w,h,60, onFrame)`; `encode(pixels, w*4)`. The `onFrame`
     callback frames per `kVideoStreamMagic` and `wire->sendBinary`.
   - ⚠ Threading: encoder callback fires on a VT thread; the wire is also read
     on the bg thread. Guard `sendBinary` with a mutex, or post frames to the
     bg thread via a queue. Don't block the game thread on the socket.
   - First cut: single player/session.

3. **STREAM mode** — `sample/tiltbuggy/src/main.cpp` (mirror the FACTORY
   block): if `getenv("STREAM")`, construct a `StreamClient(host,port,name)`
   with an input handler that `SDL_PushEvent`s the received events, install its
   frame sink, and fall through to the normal `ge::run` (direct). Spyder injects
   `STREAM=<daemon-host:port>` at launch (the relay lives on the daemon's
   HTTP addr, e.g. 127.0.0.1:3030). The local window shows the game; the remote
   player mirrors it and drives it.

4. **Oracle (spyder, class-1)** — a gated live test: `launch_app(desktop, env
   STREAM=<addr>)`, then connect to `/stream/player/<name>` and assert
   ordered, valid H.264 access units arrive (check NAL start codes / non-empty
   keyframe first), and that a synthetic input reaches the game (observe via
   `app_state`). No browser needed for the class-1 gate.

## TODO — dashboard browser player (WebCodecs)

A "Stream" panel in `internal/dashboard/index.html`:
- List servers from `GET /stream/servers`; on select, `new WebSocket(
  "ws://"+location.host+"/stream/player/"+name)` (binary).
- Parse each message: `MessageHeader` (magic,length) → for `kVideoStreamMagic`,
  strip flags+seq → feed the H.264 to `VideoDecoder` (WebCodecs) as an
  `EncodedVideoChunk` (type: key/delta from the flag) → draw the `VideoFrame`
  to a `<canvas>`. Decoder `configure({codec:"avc1.<profile>", ...})` — build
  the description from SPS/PPS if AVCC, or feed Annex-B directly (WebCodecs
  accepts Annex-B when no `description` is given).
- On first frame, send a `kDeviceInfoMagic` message with the canvas dims so the
  server sizes its render.
- Input: canvas keyboard/mouse listeners → **translate to `SDL_Event` bytes**
  (`kSdlEventMagic` + the struct) → WebSocket. This is the fiddly part — the
  wire carries raw `SDL_Event` structs (arch/layout-specific). Options: (a)
  hand-pack the few event types needed (SDL_EVENT_MOUSE_*, KEY_*) matching
  SDL3's struct layout; (b) add a small JSON input format to ServerWireBridge's
  event path so the browser sends `{type,x,y,...}` and the server builds the
  SDL_Event — cleaner, a small ge change. Prefer (b).

## Risks / open questions

- H.264 format (Annex-B vs AVCC, SPS/PPS placement) — gates the WebCodecs config.
- BGRA/RGBA byte order from the capture sink.
- Per-frame 60fps GPU→CPU readback + encode cost (dev-acceptable, but watch it).
- Threading around the shared wire (frame send vs input recv).
- Input struct layout across the browser boundary → prefer a JSON input format (b).

## Sequencing

relay (done) → ge server streaming (1–3) → class-1 oracle (4) → browser player
→ input (prefer JSON format) → perceptual acceptance in the dashboard. the old ged daemon is fully retired (T91.4 was its last pin).

## Relay Reachability & LAN Exposure (🎯T257)

The spyder daemon binds to loopback (`127.0.0.1:3030`) by default so the stream
relay and MCP control plane are not exposed to untrusted Wi-Fi networks.

Lab devices reach the loopback relay over USB without changing the bind address:

- **Desktop / iOS Simulator**: direct loopback `127.0.0.1:3030`.
- **Android devices and emulators**: `launch_player` runs
  `adb reverse tcp:3034 tcp:3034` (`internal/mcp/stream_forward.go`) and injects
  `STREAM_ADDR=127.0.0.1:3034`. 3034 is the **device relay**: a loopback
  listener (main port + 4, `SPYDER_DEVICE_RELAY_ADDR`) that serves the player's
  `/ws/wire` route and nothing else. The control port (3030) is never mapped
  into a device, because every app on the device could then call REST and MCP;
  a `tcp:3030` mapping left by an older daemon is removed at the next launch.
  Do not `adb reverse` the control port by hand. The reverse rule is removed on
  `terminate_app` or device `release`.
- **USB-attached iOS devices**: `launch_player` (or `bin/ios-usbmux-relay` for
  standalone scripts) opens a usbmux TCP forward to the player's loopback
  listener (`STREAM_ADDR=usbmux:3039`) and splices it to the device relay,
  `127.0.0.1:3034`. The
  usbmux forward is torn down on `terminate_app` or `release`.

### Opt-in LAN bind (`SPYDER_ADDR`)

Setting `SPYDER_ADDR=:3030` (or `spyder serve --addr :3030`) is an **explicit
owner opt-in** for wireless/LAN playtesting. Note the exposure: spyder's stream
relay and the ordinary `/api/v1/` / `/mcp` verbs on `:3030` are then open to the
local network (only the owner-only verbs ask for the local credential), so only
bind off loopback on a trusted private LAN. Nothing in
the device matrix or `launch_player` requires a LAN bind.

## Pigeon path: bind once, play any server (🎯T93.2)

The daemon is also a [pigeon](https://github.com/marcelocantos/pigeon)
backend (`internal/pigeonback`). A player pairs with the daemon once and
can then play every stream server registered with it, from anywhere.
Pigeon carries only player ↔ spyder. Game servers keep dialling the
loopback relay (`/ws/server`), and spyder's HTTP listener stays on
loopback.

```
player ──pigeon (relay or LAN QUIC, E2E encrypted)──▶ spyder ──loopback WS──▶ ge server
```

**State.** `~/.spyder/pigeon/identity.json` holds the daemon's long-term
static key; the relay instance ID derives from it, so it is stable across
restarts. `~/.spyder/pigeon/bindings.json` (0600) holds one pigeon v2
pairing record per bound player, keyed by the player's instance ID.

**Relay.** `--pigeon-relay URL`, then `SPYDER_PIGEON_RELAY`, then
`https://carrier-pigeon.fly.dev`. An empty value disables pigeon.
`--pigeon-relay-ca` / `SPYDER_PIGEON_RELAY_CA` names a PEM file to trust
for a private relay. Registration failures are logged and retried with
backoff (1 s doubling to 60 s); they never stop the daemon. If the listen
pool stays empty for about 30 s, the daemon registers again. A
`pigeon.NewLANServer` is passed to `Register`, so a co-located player that
sets `PreferLAN` moves to a direct QUIC path.

**Pairing.** `spyder pair` (verbs `pair_player`, `pair_status`,
`pair_confirm`) mints a single-use token that lasts 5 minutes and prints
it as a terminal QR code and as text. Once the player's handshake
completes, the player shows pigeon's 6-digit code and the operator types
it into `spyder pair`; spyder checks it against its own side of the
handshake and does not display it (🎯T286). `spyder pair --auto-confirm`
(`pair_player auto_confirm=true`) accepts the code without a human. The
daemon honours `auto_confirm` only from a caller that sends the
credential in `~/.spyder/local-auth`, which the CLI does. Nothing checks
how the token travels, so use it only when the token goes straight to a
device you control, for example over USB.
`spyder pairings` lists the bindings with their live session counts, and
`spyder pairings --revoke <peer_id>` (`pairing_revoke`) unbinds a player
and ends its sessions.

**Streams.** The player opens every stream; these names are the contract
with the player side (🎯T93.3):

| Stream | Content |
|---|---|
| `catalog` | spyder sends `{"v":1,"servers":[{"name":…,"orientation":…,"transports":[…]}]}` at once and again whenever the set of registered servers, or one of their hello fields, changes. `orientation` and `transports` are omitted when the server's sideband hello does not carry them. The player sends nothing; it closes the stream to stop. |
| `wire/<server>` | The player's wire to `<server>`, bridged into the relay exactly as `/ws/wire?name=<server>` is: the same session allocation, `player_attached` / `player_detached`, per-session server instances and teardown. Players show up in `/stream/sessions` with `player_remote` set to `pigeon:<peer>` and path class `pigeon`. |

Stream names are limited to 64 bytes, so a server whose name is longer
than 59 bytes is listed in the catalogue but has no wire. A `wire/` stream
for a server that is not registered is reset.

**Wire framing.** Each wire message (one WebSocket binary message on the
loopback hop) travels as one or more pigeon stream messages. The same
framing is used in both directions:

```
byte 0    flags: bit 0 = FINAL (last fragment of this wire message);
          bits 1-7 reserved (send 0, ignore on receipt)
byte 1..  payload (may be empty)
```

The receiver concatenates the payloads up to and including the FINAL
fragment. One pigeon record holds at most `cwire.MaxRecordPlaintext` =
1 MiB − 17 bytes, so a fragment carries at most 1 MiB − 18 bytes of
payload (`pigeonback.MaxFragmentPayload`). Receivers accept fragments of
any size and cap a reassembled message at 16 MiB, the loopback relay's
WebSocket read limit. The message type is not carried: every message
arrives as binary. The player closes its wire with CloseWrite; spyder then
detaches the session and closes its side. When the server goes away,
spyder ends the player's stream.

**Tests.** `internal/pigeonback` covers pairing with manual confirm, auto
confirm and reject; bindings surviving a restart; revoke; the catalogue
pushed on change; and wire messages larger than 1 MiB fragmented and
reassembled in both directions. These run against an in-process pigeon
relay. `make pigeon-relay-test` builds the real `pigeon` relay binary from
the linked module and runs the same flow through it. It is part of
`make test` and of the `pigeon-relay` tier in `make test-report`.
