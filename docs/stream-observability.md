# Stream path observability

Cross-cutting contract for attributing lag on the brokered H.264 path
without packet capture. Spyder is the hub; ge's server and player are
the endpoints. Target: spyder 🎯T96, ge 🎯T149.

## Topology

```
game server (server build)          player (native / browser)
  │ STREAM_ADDR=host:port                  │ stream_addr / --host
  │ /ws/server?name=…                    │ /ws/wire or /stream/player/<name>
  ▼                                      ▼
              spyder streamrelay :3030
                 session_id = sN
```

All three parties must be greppable by the same `session_id`.

## Path class

Every peer address is classified once at attach:

| Class      | Meaning                                      |
|------------|----------------------------------------------|
| `loopback` | 127.0.0.0/8 or ::1                           |
| `lan`      | RFC1918 / ULA / link-local                   |
| `public`   | Routable public address                      |
| `unknown`  | Unparseable host                             |

This answers "local vs internet" without guessing from logs.

## Spyder: `GET /stream/sessions`

JSON:

```json
{
  "sessions": [
    {
      "session_id": "s2",
      "server_name": "tiltbuggy",
      "player_remote": "192.168.1.193:40936",
      "player_path_class": "lan",
      "server_remote": "127.0.0.1:51606",
      "server_path_class": "loopback",
      "wire_remote": "127.0.0.1:52469",
      "wire_path_class": "loopback",
      "age_ms": 45000,
      "frames_s2p": 1200,
      "bytes_s2p": 4800000,
      "frames_p2s": 40,
      "bytes_p2s": 3200,
      "max_frame_bytes_s2p": 180000,
      "last_frame_bytes_s2p": 4200,
      "avg_frame_bytes_s2p": 4000,
      "fps_avg_s2p": 26.7,
      "bytes_per_sec_avg_s2p": 106666.7,
      "fps_avg_p2s": 0.9,
      "bytes_per_sec_avg_p2s": 71.1,
      "fps_1s_s2p": 60.1,
      "bytes_per_sec_1s_s2p": 2400000,
      "fps_1s_p2s": 1.0,
      "bytes_per_sec_1s_p2s": 80
    }
  ]
}
```

Opaque-pipe metrics (no H.264 decode — one WebSocket binary message = one "frame"):

| Field | Meaning |
|-------|---------|
| `*_s2p` | server → player (video messages) |
| `*_p2s` | player → server (input messages) |
| `frames_*` / `bytes_*` | lifetime totals |
| `fps_avg_*` / `bytes_per_sec_avg_*` | lifetime rates since attach |
| `fps_1s_*` / `bytes_per_sec_1s_*` | ~1s rolling window (use for hitch spotting) |
| `max_frame_bytes_s2p` | largest video message (keyframe bloat) |
| `last_frame_bytes_s2p` | most recent video message size |
| `avg_frame_bytes_s2p` | `bytes_s2p / frames_s2p` |

Attach/detach log lines include the same remotes and path classes.

Catalogue `GET /stream/servers` is unchanged (name + session count).

## Spyder: bandwidth per session (🎯T283)

`GET /stream/stats[?server=NAME][&samples=1]`, the `stream_stats` verb,
`spyder stream stats [SERVER] [--device D]` and the dashboard's Stream tab
answer "what bandwidth does this app need?". From the moment the server's
wire opens, the relay records once a second what it piped each way. Each
session reports, over its seconds:

| Field | Meaning |
|-------|---------|
| `relay.mbps_s2p` | server → player Mbit/s: p10, p50, p90, max, avg. A second in which nothing was sent counts as 0 |
| `relay.fps_sent` | messages per second the server sent |
| `relay.bytes_per_frame` | each second's mean message size, over the seconds that carried any |
| `relay.max_frame_bytes` | the largest single message |
| `relay.mbps_p2s` | player → server Mbit/s |
| `relay.bytes_s2p` … | totals |

Live sessions come first, then the last 64 that ended, newest first; an
ended session keeps its summary and (with `samples=1`) its per-second
history, up to three hours of it. The detach log line carries the p50, p90
and max Mbit/s and the p50 frame size.

The relay cannot see what the glass did with the frames. With `device`,
`stream_stats` reads that device's `PlayerFPS` lines (below) over the newest
session's span and adds `player`: presented, arrived and shed frames per
second, Mbit/s as the player measured it, transit p50/p90, the server's own
frame rate and its longest frame gap, and how many seconds fell under each
`perf` label. `player_note` says why that is missing (another device ran the
player, its log rolled over, or the player predates the perf fields).

## Ge app-channel (🎯T149) — preferred for encode/player metrics

**Wire is already MessagePack** (length-prefixed), not JSON text. In-process
APIs use `nlohmann::json` then `to_msgpack`.

**Identity** is the app-channel connection (spyder session). Payloads do
**not** re-stamp device/app id.

| Path | When | Contents |
|------|------|----------|
| `perfEmit` / existing `perf` push | ~1 Hz with game perf | Scalars: `stream_fps`, `stream_bps`, `stream_mk`, `stream_w`/`h`; player: `player_max_gap_ms`, `player_max_pump_ms`, … |
| `push("stream_stats", …)` | ~1–2 Hz window | Compact keys: server `role,name,w,h,dt,fps,bps,n,nk,np,ak,mk,ap,mp` optional `sid` (relay pipe id only); player `role,n,dec,gaps,mg,mp,…` |
| `app_state` slice `stream` | pull | Last server snapshot |

Optional `sid` = streamrelay pipe id (`sN`) for joining `/stream/sessions` —
not app-channel identity.

## Ge logs (secondary)

`StreamStats` / `PlayerLog` spdlog lines remain for grepping when no channel.

## Frame-rate attribution on the glass (ge 🎯T220)

Each second of a streamed session the player labels what limited its frame
rate and appends the label and its inputs to the existing log line, so
`spyder log <device>` (logcat / os_log / desktop stderr) retrieves it and
scripts that parse `PlayerFPS: N fps` keep working:

```
PlayerFPS: 13.3 fps over 1.05s (14 frames) cmdstream=1 last_wire=18989B last_seq=581
  perf=network-bound arr=23.8 mbps=3.62 srv=27.8 srv_prod=7.8ms srv_send=28.2ms
  srv_gap_max=416ms srv_bytes=19013 transit_p50=5427.8ms transit_p90=5561.8ms
  clk_err=2326.4ms transit_excess=7854.1ms qwait=86.6/131.0ms replay=0.1/0.2ms
  acquire=0.1ms present=0.0ms gpu=0.2/0.3ms(metal-cb) pint=74.9/99.3ms busy=0%
  shed=11 why="server 28 fps, arrived 24 fps, server sends 78%, transit +7854 ms"
```

(one line in the log; wrapped here).

| Field | Meaning |
|-------|---------|
| `perf` | `healthy`, `network-bound`, `player-render-bound`, `server-bound` or `unknown` |
| `arr`, `mbps` | frames and Mbit/s that arrived off the wire this second |
| `srv`, `srv_prod`, `srv_send`, `srv_gap_max`, `srv_bytes`, `srv_throttle` | the server's own last window from SP2Z: frames produced per second, mean frame-begin → serialised time, mean time blocked writing to the wire, longest gap between frames, bytes per frame, deliberate `GE_PERF_THROTTLE_MS` delay |
| `transit_p50/p90` | arrival − SP2F `serverUs`, corrected by the clock offset |
| `clk_err` | bound on that correction: best ping RTT / 2 (below) |
| `transit_excess` | transit p90 above the session's lowest transit in the last 60 s (offset-free) |
| `qwait` | mean/max arrival → start of the replay that drew it |
| `replay`, `acquire`, `present` | CPU ms in the sokol replay, swapchain acquire, present call |
| `gpu` | mean/max GPU ms per frame and how it was measured: `metal-cb` (command buffer GPUStart/EndTime, overlap with the previous frame removed), `vk-timestamp` (timestamp queries), `gl-timer-query` (GL_EXT_disjoint_timer_query), or `n/a(none)` |
| `pint` | mean/max present interval |
| `busy` | max(Σ replay CPU, Σ GPU) / second |
| `shed` | packets applied without drawing because a newer one was waiting |
| `stall` | present only when a server stall explains the second's hitch, whatever `perf` says (🎯T285): the server's longest frame gap in ms |

**Clock offset.** The player sends an SP2z ping (its unix-µs clock, t0)
twice a second; the server answers at once with an SP2Z carrying t0, its
receive time t1 and send time t2; the player stamps arrival t3. offset =
((t1 − t0) + (t2 − t3)) / 2, rtt = (t3 − t0) − (t2 − t1). The sample with
the lowest RTT in the last minute is used. Its error is at most rtt / 2 and
is exactly that when the path is asymmetric (a delay added only downstream
splits evenly between the directions). Pongs queue behind frame data on the
same ordered stream, so a congested link inflates RTT and `clk_err`; the
label does not depend on the offset, because `transit_excess` is a
difference of raw transits.

**Server stalls, beside the label (🎯T285).** `perf` names what limited
the second's frame *rate*, so a second can present 74 fps against a 60 fps
target, count as `healthy`, and still show visible jitter. Independently of
the label, `stall=` is logged when the glass's longest present gap is a
visible hitch (≥ 3 × budget, 50 ms at 60 fps), the server's longest frame gap
is too, and the glass gap is no more than the server gap + 2 × budget. A
hitch the server gap does not explain (a glass gap far longer than it, as
with transit jitter) is not attributed to the server. `stream_stats` counts
`hitch_seconds` and `stall_seconds` with the stall distribution, applying the
same rule to lines from players that predate the field.

**The rule**, in order (budget = 1000 / target ms, target 60 fps unless
`SPYDER_PERF_TARGET_FPS` / `perf_target_fps` says otherwise):

1. `healthy`: presented ≥ 0.9 × target.
2. `player-render-bound`: the glass's own work fills the frame: per-frame
   max(replay CPU, GPU) ≥ 0.9 × budget, or busy ≥ 80 %.
3. `network-bound`: frames were lost or held between server and glass:
   arrivals < 0.85 × the server's rate (and at least 3 frames short, since
   the server's window and the glass's second are not aligned), or server
   sends blocked ≥ 30 % of its second. This comes before the server check:
   when fewer frames arrive than the server made, the link is the tighter
   limit. Also `network-bound`: transit p90 rose above the baseline by
   ≥ 2 × budget and by more than the server's longest frame gap, a backlog
   that no server pause explains.
4. `server-bound`: the server produced < 0.9 × target, or it stalled: its
   longest frame gap ≥ 4 × budget and the glass's longest present gap is at
   most that + 2 × budget. Failing that, `network-bound` if transit p90 rose
   ≥ 2 × budget above the baseline.
5. Older server (no SP2Z): rising transit → `network-bound`; flat transit →
   `server-bound` (a constant-rate link limit looks the same).
6. Otherwise `unknown`, with the numbers in `why`.

**Limits.** Over a plain TCP relay the player stamps a frame's arrival when
its loop reads it, so a stall in the player's own loop shows up as extra
transit and queue wait (`pint` max shows the stall); pigeon stamps arrival
in its reader thread and is not affected. The server reports its last
completed window, up to a second old, so a change of regime takes a second
or two to reach the label. GPU time is unavailable on GLES drivers without
GL_EXT_disjoint_timer_query; the label then rests on replay CPU time, which
includes sokol's wait for a free in-flight frame.

**Overlay and test knobs** (env on desktop / iOS; Android intent extras):

| Env | Android extra | Effect |
|-----|---------------|--------|
| `SPYDER_PERF_OVERLAY=1` | `perf_overlay 1` | show the label and numbers on the glass (Android: a text panel; desktop: the window title) |
| `SPYDER_PERF_TARGET_FPS=N` | `perf_target_fps N` | the rate a healthy session presents |
| `SPYDER_PERF_GPU_LOAD=N` | `perf_gpu_load N` | artificial GPU load, N trig iterations per pixel over 1024² |
| `GE_PERF_THROTTLE_MS=N` (server) | — | the server sleeps N ms in every streamed frame |

ge's `tools/stream-throttle.py` caps a link's bandwidth or adds delay
between the player and the relay, without root.

## Attribution playbook

| Symptom                         | First check                                      |
|---------------------------------|--------------------------------------------------|
| Player `maxGap` / `pump max` ↑  | `/stream/sessions` `max_frame_bytes_s2p` + path  |
| `player_path_class=public`      | Accidental WAN / VPN hairpin                     |
| `wire_path_class=loopback` OK, player LAN, big max frame | Encode bitrate / resolution / keyframe size |
| Seq gaps on player, low relay bytes | Drop before relay (server send) or after (player decode) — compare rates |

## Non-goals

- Full OpenTelemetry export (can layer later on the same counters)
- Decoding H.264 inside spyder
- Production multi-tenant auth (dev LAN only, as streamrelay itself)
