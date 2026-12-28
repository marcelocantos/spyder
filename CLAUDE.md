# spyder

Cross-platform mobile development workflow assistant. HTTP-based MCP
server (Go) that sits above mobile-mcp and XcodeBuildMCP as the
session-state layer — device inventory, wake-state, and prep/run/restore
orchestration around real-device tests. iOS physical devices are a
first-class citizen (via the bundled
[go-ios](https://github.com/danielpaulus/go-ios) Go library — usbmux,
lockdown, DTX, RSD, all in-process), where mobile-mcp's WDA path
often fails; Android is supported via `adb`.

## What it owns

- Device inventory (symbolic names → platform UUIDs)
- Device state snapshots (battery, charging, thermal, foreground app)
- Fleet battery history (connected iOS/Android sampled every minute into
  `~/.spyder/telemetry.db`; dashboard tab `/dashboard#battery`) and the
  connection history beside it (🎯T347): every connect, drop, adb
  authorisation, USB/Wi-Fi, host-port and USB-speed change, queried by
  `device_history` and read-only `telemetry_query`
- Idle halt (🎯T308): emulators and simulators nobody uses that still
  load the host are halted, and the thread that started them is told;
  dashboard tab `/dashboard#idle`
- Lab power policy (🎯T194): drain trend, step-in at 10%, recharge hold
  to 30%, lease admission, and stopping idle apps it launched. It never
  sleeps or locks a device
- Large logcat buffers (16 MiB) on USB-attached Android devices,
  re-applied after each reboot (🎯T284); inventory attr
  `logcat_buffer: "off"` opts a device out
- The host adb server's lifecycle (🎯T194.5): restarted when something
  (Unity's exit) kills it, with app-channel reverse mappings restored
- Wi-Fi reachability between the Mac and USB-attached Android devices
  (`internal/lanprobe`): a probe each minute, shown as `lan` on device
  rows while it is fresh
- Session-aware test-run orchestration (`spyder run --` wraps the
  test command under an auto-acquired device reservation)
- A bundled `ios` tunnel daemon (the go-ios CLI, spawned as a child
  process in `--userspace` mode) — provides the iOS-17+ RSD endpoint
  registry that the in-process iOS adapter queries
- Stream relay, pigeon pairing (`internal/pigeonback`), dashboard, and the **spyder player**
  (`player/` → `bin/player`) — stream glass for headless game servers.
  **Transport note (2026-07-19): H.264 is deprecated in place.** The
  command-stream transport (ge SP2S, ge 🎯T128) is the default on both
  sides — the player replays sokol ops on its local GPU. The H.264
  decode path stays working but frozen (players are dev tools only,
  never store-packaged, so removal buys little): do not extend it; new
  stream/glass work targets SP2S replay (see 🎯T106 for the browser
  glass). The relay is transport-opaque either way.

## What it does NOT own

- General UI automation — that's mobile-mcp. Exception (🎯T180): Android
  `input_text` / `input_key` / `ui_tree` / `ui_tap` / `screen_secure` are
  first-class verbs so scripts can drive third-party native apps; iOS
  still fails closed to `app_input` / mobile-mcp
- xcodebuild invocations — that's XcodeBuildMCP
- iOS protocol implementations — that's go-ios (vendored as a Go
  module dependency); spyder is just its consumer
- Simulator control on macOS — that's `xcrun simctl` (Apple)
- Android protocol — that's `adb` (Google)
- Game engine / direct-mode rendering — that's ge (squz/ge). **ge and
  spyder couple only through protocols** (app channel + stream wire),
  not by linking each other's libraries.

## Build & Run

```bash
make build
make player                           # stream glass → bin/player (self-contained)
bin/spyder run -- xcodebuild test ... # wrapper: runs cmd under device reservation
bin/player --host localhost --port 3030 --name tiltbuggy

# Register with Claude Code (LaunchAgent on 127.0.0.1:3030):
claude mcp add-json --scope user spyder \
  '{"type":"http","url":"http://127.0.0.1:3030/mcp","headersHelper":"spyder local-auth headers"}'
```

### One daemon only — do not double-serve

On this Mac, day-to-day MCP is the hand-written LaunchAgent
**`com.marcelocantos.spyder`** running the released Homebrew keg (not
`brew services`), from a pinned copy (see below). The Homebrew service and the LaunchAgent must not both
own `:3030`. It logs to `~/.local/var/log/spyder.log`.

```bash
./launchd/install.sh          # once: stop brew services, load the LaunchAgent
launchctl print gui/$(id -u)/com.marcelocantos.spyder   # status (or: svc status spyder)
spyder version                # e.g. v0.84.0 — MCP initialize must match
```

**Never** run `bin/spyder serve` (or any tree-built binary) on `:3030`
while the LaunchAgent daemon is running. Two processes can both bind
(IPv4 vs IPv6/`*`), clients flip between them, and you get mismatched
versions (`v0.x` vs `dev`).

| Goal | Do this |
|------|---------|
| Normal agent / MCP work | The LaunchAgent keeps it running — leave it alone. `brew services stop spyder` must stay stopped |
| After `brew upgrade spyder` | `brew services stop spyder` (stay unloaded), then `launchctl kickstart -k gui/$(id -u)/com.marcelocantos.spyder` (or `svc restart spyder`) — **not** `brew services restart` |
| Test unreleased tree code | keep the LaunchAgent on `:3030`; `bin/spyder serve --addr :3131` |
| Sanity check | `lsof -nP -iTCP:3030 -sTCP:LISTEN` — exactly **one** spyder, pinned path (`~/.local/libexec/pinned/spyder/bin/spyder`); `launchctl print gui/$(id -u)/com.marcelocantos.spyder` shows `state = running` |

**A dev daemon is a guest (🎯T334–🎯T336).** It shares the adb server,
the Android devices' wireless attachments, the iOS tunnel on
`127.0.0.1:60105` and the resident XCTest runners with the release
daemon. A dev build (`version=dev`) uses them and acts on a device only
when asked. It runs none of the background managers: wireless
discovery and enrolment, the adb server supervisor, logcat buffers,
stay-awake, the LAN probe, idle halt, the power policy, the wedge
monitor, the host Wi-Fi monitor, resident-agent supervision, tunnel
grooming and tunnel ownership. Set `SPYDER_OWNER=1` only with the
release daemon stopped. On 2026-12-14 two dev daemons on the same
machine took the production tunnel away, and one rejected the owner's
Fold's wireless attachment every five seconds, so the Fold chimed until
the daemon was stopped. Give a proof daemon an `inventory.json` that
lists only the lab devices it tests.

The owner records the tunnel it owns in
`~/.spyder/iostunnel/owner-60105.json`. The next daemon adopts only the
tunnel that record names, and only after the daemon that wrote it has
exited. An unrecorded orphaned `ios tunnel` on the port is stopped and
replaced. Any other holder makes `Start` fail with the holder's pid and
command line.

Wireless reconnects back off (🎯T336) and never stop for good. When an
attachment is dropped within two minutes of each reconnect, reconnects
slow from 30 s to 30 min apart; after four such drops a personal device
(`availability: personal-daily`) is retried only 5 to 30 min apart. It is
retried at once when it rejoins the network or changes port, when the Mac
wakes, on USB, or on `spyder wifi-resume [--device X]`. A connect that
attaches and fails its identity proof backs off the same way. While a
personal device has been on the network but unusable for 10 minutes, one
jevons notice (`device:<serial>/unreachable`) is up.

A daemon never disconnects an attachment for a device it holds no
enrolment for, and a daemon with a private `SPYDER_DATA_DIR` runs no
wireless discovery (set `SPYDER_OWNER=1` to run it). On 2026-12-20 a
lab run's second daemon disconnected the owner's Fold within seconds of
every reconnect.

After any local serve experiment, stop the tree binary. Do not `brew
services start spyder` — that loads Homebrew's own launchd job, which
fights the LaunchAgent for `:3030`.

**Pinned copy (privacy grants).** macOS keys a privacy grant to a
program's real path plus signature, and Homebrew's real path contains
the version, so every `brew upgrade` re-raised the permission dialogs
(an unanswered removable-volume dialog blocks `/Volumes/Storage`).
`launchd/run-spyder.sh` therefore runs `daemon-pin path spyder bin/spyder
com.marcelocantos.spyder`, which keeps a copy of the whole keg at
`~/.local/libexec/pinned/spyder/` (so `libexec/spyder/{ios,player}` still
sit beside the binary) and refreshes it only when the installed version
or binary changes. Rules:

- The pinned copy of the released keg counts as the release. Tree builds
  still stay off `:3030`.
- `ps -o comm= -p <pid>` for the daemon shows the pinned path, not
  `Cellar/…`. Restarting through the LaunchAgent (`svc restart spyder`,
  `launchctl kickstart -k …`) re-resolves the wrapper, so it picks up a
  new brew version by itself; nothing else needs to change after
  `brew upgrade`.
- Never point the plist at `/opt/homebrew/...` directly and never use
  `brew services`. Without `daemon-pin` the wrapper runs the Homebrew
  binary as before.
- Test the resolution with `launchd/run-spyder.sh --print-bin`.

### Restarts and lab runs

Device runs hold leases and sessions on a daemon, and a restart kills
them: every runner is SIGTERMed and reservation cleanup fails. Before
restarting or redeploying the LaunchAgent daemon (`:3030`) or a dev
daemon (`:3131`), run `cv -pools` and look at the `lab` pool. If a job
holds it, wait for it to finish or queue the restart behind it:

```bash
cv -d -pool lab -label 'spyder restart' -- launchctl kickstart -k "gui/$(id -u)/com.marcelocantos.spyder"
```

Afterwards, check `reservations` for leases the killed run left behind,
and tell the thread that owns the run so it can rerun.
`scripts/release-publish.sh` waits for the lab group to go idle before
it restarts.

## Architecture

- **main.go** — single entrypoint. Subcommands: `serve` (HTTP MCP + REST
  server), `run` (test-wrapper), `doctor`, `status`, `version`,
  `help-agent`, plus device-tool CLI proxies that POST to the daemon
  (`devices`, `screenshot`, `launch-player`, … — see the usage string).
- **internal/daemon** — wires `github.com/mark3labs/mcp-go`'s
  `MCPServer` and `StreamableHTTPServer` with spyder's tool handlers.
  Spawns the bundled `ios` tunnel as a child process at startup;
  reaps it on shutdown.
- **internal/iostunnel** — supervisor for the `ios tunnel start
  --userspace` subprocess.
- **internal/goios** — per-UDID session helper around go-ios:
  walks tunnel-info → RSD-handshake → enriched DeviceEntry once,
  caches the result, hands callers a populated DeviceEntry that
  go-ios's instruments / installationproxy / appservice / syslog
  packages expect.
- **internal/mcp** — `Handler` + `Definitions()`. `Definitions()`
  advertises a single MCP tool, `app_exec` (🎯T88). `toolHandlers()`
  is the verb table (REST `POST /api/v1/<verb>` and Starlark builtins).
- **internal/device** — `Adapter` interface; `ios.go`, `android.go`,
  and `desktop.go` implementations. iOS uses go-ios as a Go module
  dependency (`installationproxy`, `instruments`, `appservice`,
  `syslog`, `crashreport`, `zipconduit`); Android shells out to `adb`;
  desktop execs a local binary.
- **internal/inventory** — symbolic name resolution, JSON-backed
  (iOS / Android / desktop entries).
- **internal/paths** — `~/.spyder/` path conventions.
- **internal/pigeonback** — pigeon pairing backend. The daemon registers
  with a relay so a player bound once can play stream servers on this
  machine. An empty relay URL disables it.
- **internal/lanprobe** — Wi-Fi reachability between the Mac and
  USB-attached Android devices (ping toward the device, a UDP beacon
  back, and the player's pigeon path counts).

## Device Inventory Format

JSON array at `~/.spyder/inventory.json`:

```json
[
  {
    "alias": "iPad",
    "short": "iPad",
    "platform": "ios",
    "ios_uuid": "00008103-001122334455667A",
    "ios_coredevice": "00000000-0000-0000-0000-000000000001",
    "notes": "Preferred iPad test device"
  }
]
```

`ios_uuid` — from `ios list` (go-ios) or `xcrun xctrace list devices`.
`ios_coredevice` — from `devicectl list devices` (iOS 17+).

## Convention Notes

- Apache 2.0, short-form SPDX headers on every .go file.
- Go 1.26.1, `go.mod` at repo root (flat layout — no nested `go/` subdir).
- `~/.spyder/` holds runtime state (inventory).
- MCP advertises `app_exec` only (clients see a server-prefixed name
  such as `mcp__spyder__app_exec`). REST and Starlark use unprefixed
  verb names from `toolHandlers()` (`devices`, not `spyder_devices`).

## Testing

```bash
go test ./...
```

**Tests run on the laptop, not in CI.** spyder's value surface (real
iOS/Android devices via go-ios + `adb`, the bundled tunnel daemon's
RSD path, on-device DTX) can't be reproduced in any hosted CI runner.
There is no hosted CI.

Instead, the laptop is the test runner and `TEST-REPORT.json` at the
repo root is the attestation:

- `scripts/test-report.sh` (invoked via `make test-report`) runs every
  suite and writes `TEST-REPORT.json`. The suites are:
  1. `go-unit` — `go test ./...` with the `SPYDER_LIVE_*` variables
     unset, plus `github.com/danielpaulus/go-ios/ios/installationproxy`.
  2. `network-dom` — no command of its own. It is the outcome of
     `TestDashboard_NetworkTabInRealBrowser`, read from the `go-unit`
     run. When that test finds no Chrome it skips, and this suite is
     recorded as skipped although `go-unit` passed.
  3. `pigeon-relay` — `make -s pigeon-relay-test`.
  4. `govulncheck` — `GOWORK=off govulncheck ./...`. This suite is
     skipped when `govulncheck` is not on `PATH`.
  5. `player-wire` — on macOS, `make check-wire` and then
     `./scripts/check-wire-ge-test.sh`. `make check-wire` runs the
     player layout oracle, `make -C player check-blobstore`,
     `make -C player check-replay`,
     `make -C player check-perf`, `make -C player check-audio-playout`,
     `make -C player check-pigeon-framing`,
     `make -C player check-sigpipe`,
     `make -C player check-ios-variants`, and `scripts/check-wire-ge.sh`.
     Other operating systems skip this suite.
  6. `live` — `go test -run '_Live$' ./internal/device/...`, gated on
     `SPYDER_LIVE_UDID`. It needs a paired iOS device and the bundled
     `ios tunnel start --userspace`, which spyder spawns.
  7. `live-sim` — `go test -run '_Live$' ./internal/simlease/`, gated
     on `SPYDER_LIVE_SIM_RUNTIME` (for example `iOS 18.6`). It boots a
     throwaway simulator.
  8. `live-lan` — `go test -run '_Live$' ./internal/lanprobe/
     ./internal/streamstats/ ./internal/logcatbuf/` without
     `TestReconnectAndroid_Live`, gated on `SPYDER_LIVE_ANDROID_SERIAL`
     (a USB-attached Android device on the Mac's Wi-Fi). A pass needs
     the one-way simulation to have finished. `SPYDER_LIVE_LOGCAT_REBOOT=1`
     also reboots the device so the suite can check that the logcat
     buffer is applied again after boot.
  9. `live-lan-reconnect` — `TestReconnectAndroid_Live` in
     `./internal/lanprobe/`, which toggles the device's Wi-Fi. It needs
     `SPYDER_LIVE_ANDROID_SERIAL` and `SPYDER_LIVE_WIFI_RECONNECT=1`.
     Without both, the report records it as skipped.
  10. `live-appraise` — the static-gate appraisal tests under
      `./internal/mcp/`, gated on `SPYDER_LIVE_APPRAISE_DEVICE`. It
      needs that device and a Claude login.
  11. `live-fold` — `TestFoldCycle_Live` in `./internal/mcp/`, gated on
      `SPYDER_LIVE_FOLD_SERIAL` (a foldable Android emulator). It folds,
      half-opens and unfolds the emulator, screenshots each display and
      runs the bundled `fold_cycle` script.
  12. `live-avd` — `TestFoldableAVDCreateBoot_Live` in
      `./internal/simemu/`, gated on `SPYDER_LIVE_AVD_IMAGE` (an
      installed system image package). With the daemon's PATH, which
      has no Android SDK directories, it creates a foldable AVD, boots
      it, shuts it down and deletes it.
  13. `live-duo` — `TestDuoDisplays_Live` in `./internal/mcp/`, gated
      on `SPYDER_LIVE_DUO_UDID` (a booted iPhone Duo simulator). It
      screenshots both screens and checks that posture fails closed.
  14. `live-idle` — `TestIdleHalt_Live` in `./internal/mcp/`, gated on
      `SPYDER_LIVE_IDLE_AVD` (an AVD that is not running) and
      `SPYDER_LIVE_IDLE_SIM_TYPE` (a simctl device type; optional
      `SPYDER_LIVE_IDLE_SIM_RUNTIME`). It boots the emulator and two
      throwaway simulators, leaves them idle, and checks that the idle-halt
      watcher (🎯T308) halts the emulator and one simulator and leaves the
      simulator with a keep-alive booted. Run it outside the lab pool.
- A skipped suite yields `overall: partial`. A failed suite yields
  `overall: fail`. `overall: pass` means every suite passed.
- `make pre-release` runs `scripts/check-test-report-fresh.sh`. The
  script accepts a report whose `overall` is `pass` or `partial`, and
  whose `head_sha` is an ancestor of `HEAD` with no later change on
  the paths it watches (`internal/`, `bridge/src/`, `bridge/tests/`,
  root `*.go` files, `Makefile`, `go.mod`, `go.sum`,
  `bridge/pyproject.toml`, `bridge/uv.lock`, and `scripts/`). It does
  not watch `player/`.
- The report is an attestation — *the engineer ran these tests, here
  are the per-suite outcomes*. Keeping it up to date relative to the
  code is the engineer's responsibility.

Before pushing to `master` or cutting a release: `TEST-REPORT.json`
should reflect a recent run with `overall ∈ {pass, partial}`.
Run `make bullseye` during development and `make pre-release` before
tagging.

## Delivery

Land on `master` by direct push — no PR ceremony, no feature branch
requirement. Long-lived topic branches are fine for WIP, but shipping is
`git push origin master` (or `/push`, which skips PR creation here).

Releases are local (vellum/tapper shape): `VERSION=0.N.0 make release`
runs `pre-release`, packages the darwin-arm64 tarball (codesigned
spyder + bundled ios + spyder-killusbmuxd), `gh release create`s it,
and `tapper push`es the Homebrew formula. After `brew upgrade spyder`,
restart with `launchctl kickstart -k gui/$(id -u)/com.marcelocantos.spyder`
— not `brew services restart`. Day-to-day MCP is the released Homebrew keg
(run from its pinned copy) under the LaunchAgent (see **One daemon only** above).

Standing authorization (owner, 2026-11-15): agents may cut a spyder
release through `/release` whenever verified work is ready, without
asking first. MINOR bumps only, as always.

## Gates

profile: base
override:
  - pr-workflow: skip

Direct push to `master` is the default delivery path. `/push` must not
open a PR for this repo unless the user explicitly asks for one on a
non-default branch.

## Plateau

Current product plateau is **Plateau P** — see [docs/plateau-p.md](docs/plateau-p.md).
ge is the engine; spyder is the sole control plane. `ged` is gone.
