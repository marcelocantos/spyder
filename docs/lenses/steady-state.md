# Steady-state lens — spyder

Date: 2026-12-09. Lens: steady-state, version 1. Product kind: daemon
(HTTP MCP, REST, dashboard, and a supervised iOS tunnel). The lens
applies: the installed process runs all day.

Mode: analysis and measurement only. No product code changed. Intake
checked the claims against this commit and filed the targets. See
Filed.

## Baseline

The installed binary is the pinned LaunchAgent copy at
`~/.local/libexec/pinned/spyder/bin/spyder`. `go version -m` reports
`vcs.revision=900e653ab8dd16424173a5b1c7c6ba403b94e0c0`,
`vcs.modified=false`, built with go1.27.4. That revision is this
worktree's HEAD at measurement time, tag `v0.118.0`. The daemon was
left running. Nothing was signalled, restarted, or attached. No second
spyder was started, so idle beside the installed daemon was not
measured. The project does document that mode (`bin/spyder serve
--addr :3131`, LaunchAgent left on `:3030`).

Process: pid 8201 for the whole window, Loadmon id
`00002009-0000-0000-6b18-532c0008e012`, workload `svc:spyder`. `ps`
lstart Wed Dec 9 05:57:48 2026. Elapsed time at the first snapshot
12:29:11. Host has 16 CPUs (`ncpu` from Loadmon).

One cv job, id 745, pool `default`, label `spyder steady-state
sample`. It ran a script under this worktree's `.lens/` (not
committed). Thirty-one samples, 60 seconds apart. Wall clock
2026-12-09T18:26:59+1100 to 2026-12-09T18:57:48+1100, 1,844.3 seconds.
Each sample read `ps -o rss=,time=` before and after
`top -l 2 -s 30 -pid 8201 -stats pid,idlew` (the second sample is the
wakeup number; `top` itself took 31–48 seconds), then `footprint -p`,
`ps -M` thread count, and `lsof -nP -p`. A side poll of
`ps -ax -o pid=,ppid=,time=,ucomm=` every 0.5 seconds recorded
descendants of 8201. That poll misses a process that exits inside the
gap, so spawn counts from it are lower bounds. `ps` time of those
flashes is usually `0.00` (hundredths). The descendant CPU sum is not
the child cost.

Loadmon `cpu` on this host is percent of all cores, own time plus
reaped children. CPU-seconds in an interval are
`cpu / 100 × 16 × seconds`. A stored minute row is that percent over
60 seconds; the 5-second ring is the same percent over its step.
`written_bytes` is the bytes written during the interval.
`mem_bytes` is absolute; minute rows are whole megabytes.

This window is typical load on a busy host, not an idle machine and
not a machine with no devices. One-minute load average during the
samples ran from 34 to 190 (median 118). CPU-seconds are time on CPU,
so that load does not add itself into the rates below. Established
TCP sockets sat between 18 and 25, all to `127.0.0.1`, including
accepts on `:3030`, one connection to adb `:5037`, and one to the
tunnel registry `:60105`. Ten `POST /api/v1/sim_leases` arrived from
`127.0.0.1` during the window. A `qemu-system-aarch64` child was
already running; its cost is reported separately and is not in the
daemon rates.

### Own CPU

`ps` `time` is the daemon's own CPU, not its children. Script
start 432.3 seconds, end 448.95 seconds, over 1,844.3 seconds of
wall: 16.65 seconds, 32.5 CPU-seconds per hour.

The after-`top` series, which is what the per-minute rates use, runs
from 432.50 to 448.95 over 1,815.1 seconds: 16.45 seconds, 32.6
CPU-seconds per hour. Thirty gaps between those readings: median
33.2, minimum 27.0, maximum 37.5, population standard deviation 2.1.
Forty-two windows of 9–11 minutes: minimum 31.8, maximum 33.6, median
32.4. During the `top` window the own rate's median was 18
CPU-seconds per hour; between those windows the median was 55. The
timers land in bursts, and many of them missed the 30-second `top`
sample. One sub-second gap (0.16 seconds of CPU over 0.93 seconds)
reads as 617 CPU-seconds per hour and is `ps` hundredths over a short
gap, not a sustained rate.

### Own CPU plus reaped children

Loadmon over the same window, 377 rows at a 5-second step, successive
timestamps spanning 1,908 seconds: 114.3 CPU-seconds, 216
CPU-seconds per hour. The same rows summed on a uniform 5-second step
are 215 CPU-seconds per hour. The life of this process, 777 unique
minute rows spanning 12.93 hours, mean `cpu` 0.372 percent of the
machine: 214 CPU-seconds per hour. 0.372 percent of 16 cores is 0.060
cores. The end-of-window process snapshot's `reaped_cpu_ns` is the
counter at that instant (0.087 seconds), not an hourly rate.

The gap between Loadmon and `ps` is about 183 CPU-seconds per hour of
reaped children. Which of those seconds are `adb`, `devicectl`, or
`xcrun` was not separated.

### Idle wakeups, threads, files

All 31 second samples of `top -l 2 -s 30` reported `idlew` 0.0. At
`top`'s resolution the daemon is under one idle wakeup per second.
Threads: 30 on every sample. `lsof` file count (header excluded): 53
to 63, first sample 54, last sample 57. `lsof -F` types at the start:
1 DIR, 12 REG, 1 CHR, 1 KQUEUE, 3 PIPE, 4 unix, 24 IPv4, 1 NPOLICY,
6 IPv6. At the end IPv4 was 28 and the rest were unchanged.

### Memory

`footprint -p` rounds the physical footprint to a megabyte. The 31
readings were 139 MB (8), 140 MB (6), 141 MB (5), and 142 MB (12).
First reading 139 MB, last reading 142 MB. RSS from `ps` started at
169,824 KB, dipped to 164,176 KB, and ended at 167,472 KB.

Loadmon's bytes are finer, and they rise. Minute rows for this life:
48 MB at the first row, 142 MB at the last. Least squares of
megabytes against hours is 8.40 MB per hour over all 777 rows, and
8.41 MB per hour after dropping the first 10 minutes (767 rows).
Hourly shape, first row to last row of that hour, in the 1 MB
resolution Loadmon stores:

| Hour | Start MB | End MB | Change | Logical writes |
|---|---:|---:|---:|---:|
| 0 | 48 | 44 | −4 | 9.5 MB |
| 1 | 45 | 47 | +2 | 9.0 MB |
| 2 | 46 | 46 | 0 | 9.0 MB |
| 3 | 46 | 75 | +29 | 272 MB |
| 4 | 71 | 110 | +39 | 10.7 MB |
| 5 | 110 | 111 | +1 | 10.7 MB |
| 6 | 111 | 109 | −2 | 10.2 MB |
| 7 | 110 | 114 | +4 | 10.0 MB |
| 8 | 114 | 117 | +3 | 10.1 MB |
| 9 | 117 | 121 | +4 | 10.3 MB |
| 10 | 121 | 132 | +11 | 10.2 MB |
| 11 | 132 | 136 | +4 | 9.9 MB |
| 12 | 136 | 142 | +6 | 9.5 MB |

Hours 0–2 sit near 46 MB. Hours 3 and 4 step up by 29 MB and 39 MB.
Hours 5–12 keep climbing, including the sample window. Exact bytes
on the 5-second rows during the sample: 145,916,936 to 149,898,248
(+3.8 MB in 1,908 seconds). Growth was still going in hour 12. The
cause was not identified. No profile was taken; attaching to the
daemon was out of bounds. The 1 MB rounding of `footprint` hides this
slope inside a 30-minute sample.

### Disk

Loadmon `written_bytes` summed over the 12.93-hour life: 390,916,096
bytes, 30.2 MB per hour. Hour 3 is 272 MB of that. The other hours
are 9.0–10.7 MB each. The sample window's 5-second rows sum to
5,427,200 bytes, 10.2 MB per hour.

Top-level entries under `~/.spyder`: 82 of 84 unchanged. `battery/`
grew 819,007 bytes (1.60 MB per hour, same file count).
`wedge-snapshots/` grew 1,596 bytes and 3 files. The daemon log
`~/.local/var/log/spyder.log` kept its inode (no rotation) and grew
76,803 bytes, 739 lines, 150 kB per hour. Logical writes are larger
than directory growth because files are rewritten.

### Children and log lines

Descendants seen at least once, 1,001 records, all of the short-lived
tools parented by 8201 except `netsimd` (child of qemu), one `zsh`,
and one `PlistBuddy`. Counts and the hourly rate if the 0.5-second
poll had seen every one (it did not):

| Command | Seen | Per hour, lower bound | Notes |
|---|---:|---:|---|
| adb | 717 | 1,400 | every one ppid 8201; visible CPU sum 6.9 s |
| ping | 144 | 281 | every one ppid 8201; median observed life 0 |
| devicectl | 59 | 115 | one observation each; median observed life 0 |
| xcrun | 7 | 14 | one observation each |
| ioreg | 18 | 35 | one observation each |
| ps | 21 | 41 | |
| spyder | 10 | 20 | one observation each, 0 CPU-seconds visible |
| networksetup | 8 | 16 | max two observations; not a measured hang |
| zsh | 8 | 16 | |
| simctl | 4 | 8 | |
| ios | 1 | resident | pid 9317, +0.90 CPU-seconds over the sample span, 1.8 CPU-seconds per hour |
| log | 1 | resident | pid 10537, 0.02 CPU-seconds total, flat |
| qemu-system-aarc | 1 | resident | see below |
| netsimd | 1 | resident | child of qemu, +7.9 CPU-seconds over the sample |

The poll's first-seen to last-seen span is not a residence time. It
keys by pid, so two sightings of a reused pid look like a long life.
`ios`, `log`, and `qemu` were present on every poll (about 3,229
observations over 1,879 seconds). `networksetup` and the long-looking
`adb` pid were sighted a handful of times, which is a short process,
not a 15-minute block.

Log stems in the 76,803 bytes appended during the 1,844 seconds.
Device identifiers are not copied here.

| Stem | Count | Per hour |
|---|---:|---:|
| `ios usbmux devices` | 201 | 392 |
| tunnel "Connected" | 120 | 234 |
| tunnel "Received connection request" (two shapes) | 120 each | 234 |
| `goios resolve: start` | 65 | 127 |
| `goios resolve: ok` | 56 | 109 |
| `goios resolve: failed` | 9 | 18 |
| `sim_leases` dispatch, and the matching POST | 10 | 20 |
| power-policy stop that failed in GetDevice | 9 | 18 |
| power-policy stop for a path that is not a device | 3 | 6 |
| wedge snapshot written, `wedged=true`, trigger `goios.resolve.GetDevice` | 3 | 6 |

Each `ios usbmux devices` line is one census that did not join an
in-flight one. `listUncached` logs it before `devicectl`, and every
such census runs `devicectl list devices` when `xcrun` is on `PATH`
(`internal/device/ios.go:645` and `:770`).

### Qemu, separate from the daemon

pid 37603, ppid 8201, already up at the first sample. Its `ps` time
moved from 67,817 seconds to 69,868 seconds across the 1,808-second
sample span: 2,051 CPU-seconds, 1.13 cores. `netsimd` (pid 37709) is
its child. This is an emulator the daemon had already launched. It is
not part of the 32.6 or the 216. The sim-lease reaper releases expired
and pending leases only (`internal/simlease/simlease.go:681`) and does
not list simulators when nothing is due. Whether a leftover emulator
should have been reaped is an owner decision. It was not inspected
with adb.

## Findings

Ranked by share of the machine cost, then by whether the cost stays
flat. The 183 reaped CPU-seconds per hour are the largest share of
the daemon's 216, and the two exec loops below are the spawners the
poll and the log can see. Their split of that 183 was not measured.

### 1. One iOS census per device, on top of the tick's own census

`superviseIOSAgents` calls `TickAgents` every 30 seconds
(`internal/daemon/daemon.go:111`, `:348`). `TickAgents` lists iOS
devices once, then `Tick`s each of them
(`internal/mcp/agent_control.go:93`). `Tick` observes
(`internal/agent/agent.go:354`, `:707`). `Probe` calls `tethered`,
and `tethered` calls `IOS.List()` again (`internal/device/ios_agent.go:329`,
`:422`). `List` singleflight-joins only a caller that arrives while a
census is in progress (`internal/device/ios.go:601`). It does not
reuse a census that just finished. Each census that runs logs
`ios usbmux devices` and execs `devicectl list devices`.

The battery sampler lists again once a minute
(`internal/battery/battery.go:20`, `internal/mcp/battery.go:166`).
`devicesTTL` of 1.5 seconds applies to the HTTP `devices` handler
only (`internal/mcp/tools.go:258`). The dashboard's 5-second refresh
calls `app_channel_list`, not `devices`
(`internal/dashboard/index.html:421`, interval at `:1851`).

The per-device lists do not join the tick's census. `TickAgents`
waits for its `List` to finish, then calls `Tick` one device at a
time, and `tethered` is the first thing `Probe` does. Each
`IOS.List` therefore starts after the previous census has closed
its singleflight (`internal/device/ios.go:601`). `List`'s own
comment says a caller that arrives after a census finished starts
a fresh one. The supervisor's probe is `AutomationHost.Probe`
(`internal/mcp/agent_control.go:37`).

Measured: 201 censuses in 1,844 seconds, 392 per hour, 6.5 per minute.
A 30-second tick that lists once, plus one extra list per attached
phone inside `Probe`, plus the battery list, is 7 lists a minute for
two phones: 420 an hour. Those per-device lists are not eligible for
singleflight. The 28-an-hour gap down to 392 is overlap between
loops, or the two-phone inference being approximate. One phone would
be about 180 an hour and does not fit; three phones would be about
540. The device count is that inference. Inventory was not read.

`Probe` also runs `xcrun devicectl device info lockState` per device
per tick (`internal/device/ios_agent.go:464`). That exec logs nothing,
so the 392 census lines undercount `devicectl` execs by those
lock-state calls. The 0.5-second poll saw 59 `devicectl` and 7
`xcrun` processes, almost all shorter than the poll.

Symptom: per-tick exec, and recomputing a result the tick already
has. The inner `List` is the same census `TickAgents` just took.

### 2. Android listing and LAN probes shell out every minute, from three loops

`AndroidAdapter.List` runs `adb devices -l` and then two `getprop`
execs per online device (`internal/device/android.go:50`, `:101`).
The battery tick calls it. The LAN probe calls it once a minute
(`internal/mcp/lan.go:32`, `:133`). The logcat-buffer tick also calls
`lanTargets`, which lists again (`internal/mcp/logcat_buffer.go:22`,
`:107`). The LAN prober then pings each non-emulator target
(`internal/lanprobe/probe.go:198`, three packets in one `ping`).
The battery tick also calls `State` per device.

Measured, as lower bounds: 717 `adb` children of 8201 (1,400 per
hour) and 144 `ping` children (281 per hour). Visible `adb` CPU in
the poll is 6.9 seconds, which prices only the processes the poll
caught. The 183 reaped CPU-seconds per hour are the real price, shared
with the iOS execs above and not split.

`adbserver` is not this loop. It holds a blocking `host:track-devices`
socket and restarts the server only when that socket dies
(`internal/adbserver/adbserver.go:84`, `:147`).

### 3. Footprint was still climbing after 13 hours

8.40 MB per hour across 12.93 hours, 8.41 MB per hour after the first
10 minutes. Hours 0–2 are flat near 46 MB, so this is not the warmup
the lens sets aside. Hours 3–4 step (+29 MB, +39 MB) and hour 3 also
writes 272 MB. Hours 5–12, and the sample itself, keep rising (hour
12 is +6 MB) without another write spike, so the slope is not the
battery directory and not the log. No cause is named. A fix that
drops retained history, or restarts the process, would be a behaviour
change; a local leak fix would not. This pass cannot tell which.

### 4. The go-ios device cache expires every minute

`cacheTTL` is 60 seconds (`internal/goios/session.go:47`). The comment
there says one fresh tunnel-info and RSD handshake per device per
minute under steady load. Measured: 65 resolve starts, 56 ok, 9
failed, in 1,844 seconds (127 starts per hour). Three wedge snapshots
were written on `goios.resolve.GetDevice` with `wedged=true`. The
failures are evidence the handshake is not free. The tunnel child
that serves those connections used 1.8 CPU-seconds per hour and
logged 234 connection lines an hour; the child is cheap and the log
is chatty. Lengthening the cache changes how quickly a replug or a
wedged tunnel is noticed. That is an owner decision.

### 5. Host Wi-Fi repeats the wedge's ioreg, and networksetup has no deadline

The wedge monitor runs `IsWedged` every 30 seconds: `ioreg -p IOUSB`
plus an in-process usbmux list (`internal/wedge/monitor.go:28`,
`internal/wedge/parity.go:33`). Host Wi-Fi, also every 30 seconds,
calls `wedge.IsWedged` again and runs `networksetup` with
`exec.Command` and no timeout (`internal/hostwifi/monitor.go:18`,
`UsbWedged` at `:45` and `IsWedged` at `:46`,
`internal/hostwifi/status.go:30`, `:36`, and `:51`). The poll saw 18 `ioreg`
and 8 `networksetup` processes, a lower bound, and did not price
them. Usbmux cannot notify the kernel's IOUSB count, so the wedge
poll itself is the right shape. The second `ioreg` and the missing
deadline are the extra. Behaviour is unchanged when `networksetup`
returns promptly. Share of the 216 CPU-seconds per hour: unmeasured.

## Proposed targets

Each one is a desired state. The ratchet is first; the others depend
on it. Intake filed them; the classifications below are the ones
intake used after reading the source. Finding 2 is verified and has
no target of its own: sharing one Android list across the battery
tick, the LAN probe, and the logcat-buffer tick would change how
devices are probed, and this pass named no bound for that. The
1,400-an-hour `adb` figure stays evidence on the ratchet. It is not
a hermetic bound. `make test` (`Makefile:109`) is
`go test ./...` plus the Darwin wire checks and the pigeon relay
test, and is the wrong place for a soak. `make bullseye`
(`Makefile:142`) and `make pre-release` (`Makefile:168`) are the
slow checks this repo already has. There is no hosted CI.

### Ratchet — soak band and a separate slope job

Mechanical gate. A check outside `make test` fails when a 10-minute
run of the daemon leaves the band measured here, and a detached cv
job fails when the multi-hour memory slope leaves its band.

From this single window, the 10-minute own-CPU band is 31.8–33.6
CPU-seconds per hour (median 32.4, 42 windows). One-minute own-CPU
readings ran 27.0–37.5 (median 33.2, standard deviation 2.1). Idle
wakeups were 0.0 on all 31 samples of `top -l 2 -s 30`. A 10-minute
assertion that uses a single minute will false-fail. One window is
not a tolerance: the locked band stays at least this wide until ten
runs, including some under load, or until a quantity is shown not to
move with load. The census log line ran at 392 per hour, and the
`adb` poll lower bound ran at 1,400 per hour. Those rates move with
the devices attached, so they are not hermetic bounds. A hermetic
soak has to stub `devicectl` and `adb`, or the gate follows whatever
this Mac has plugged in.

This pass did not run three idle runs, a side-by-side process, or a
fresh process. End-of-run footprint on a process that has already
been up for 13 hours (142 MB here) is not the baseline for a
10-minute soak of a new process. The slope job is where footprint
is locked: least squares after the first 10 minutes, on Loadmon
bytes or on `footprint` sampled finer than 1 MB. Today's number is
8.4 MB per hour over 12.9 hours. The 4-hour slope stays a cv job,
not a step of `make test`.

Trade-off: a stubbed soak will not see a regression that only appears
when `devicectl` or `adb` really runs. The log line count on the
installed daemon, sampled the way this pass sampled it, is the check
that still sees that.

### One iOS census per agent tick

Design. Owner decision required. The source does list twice: the
tick's census, then one more per device, and those calls do not
join. Reusing the tick's list would serve a finished census.
`IOS.List` refuses that (`internal/device/ios.go:604`), and 🎯T170
achieved the same refusal. `TickAgents` already holds the list.
`Probe` would take the tethered bit from that list instead of
calling `List` again. Desired state, if the owner wants it: one
`devicectl list` per 30-second agent tick, shared by every device
on that tick, plus the battery tick's own list. User-visible device
set is the census just taken. Evidence: 392 censuses per hour
against about 180 from the outer tick plus battery alone. The test
that pins the limit is a tick with two devices and one `devicectl`
invocation, and a later caller that still gets a fresh census.

### No devicectl while nothing is supervised

Design. Owner decision required. `TickAgents` probes every listed
phone, including `lockState`, whether or not an automation owner or
a runner exists. Desired state: no `devicectl` exec for a device
with no owner and no runner; tether comes from the usbmux listener
the daemon already runs (`StartDeviceListeners` in `daemon.go`).
Trade-off: a lock change on an unsupervised phone is noticed at the
next real consumer, or by a slow backstop. The interval is the
owner's. The test that pins the limit is a phone that locks with no
reservation and a following `Tick` that does not exec `devicectl`.

### go-ios cache lifetime

Design. Owner decision required. Desired state: a steady attached
phone does not pay a tunnel handshake every minute, and a replug or
a wedged tunnel still surfaces inside a bound the owner picks.
Evidence: 127 resolve starts per hour, 9 failures, 3 wedge snapshots
on `GetDevice`. Trade-off: a longer `cacheTTL` (`session.go:47`)
delays that surface. The test that pins the limit is an unplug during
the cache window and a caller that observes the drop by the bound.

### A deadline on networksetup

Mechanical. Each `networksetup` in `status.go` (`:30`, `:36`, `:51`)
runs under a context deadline. When the command returns promptly,
`ReadStatus` is unchanged. The test that pins the limit is a
`networksetup` that never exits and a monitor that continues to
tick. Share of CPU was not measured. This does not change how
devices are supervised, leased, or probed.

### One ioreg

Design. Owner decision required. Host Wi-Fi would use the wedge
monitor's last `IsWedged` result instead of execing `ioreg` again.
Desired state, if the owner wants it: one `ioreg` per 30 seconds,
from the wedge monitor. The wedge bit host Wi-Fi sees can be as old
as one wedge poll. The wedge monitor's own poll stays. 🎯T274,
🎯T277, and 🎯T281 stay the episode-machine targets.

### Footprint slope after warmup

Design until a cause is named. Desired state: after the first 10
minutes, the installed daemon's footprint slope over a day stays
inside a band much tighter than 8.4 MB per hour, measured without a
debugger. Evidence: 8.40 MB per hour over 12.93 hours, still +6 MB
in hour 12, with a step in hours 3–4 that is not explained by the
battery directory or the log. No patch is proposed here. The slope
cv job in the ratchet is the guard.

### A launched emulator is either a lease or gone

Design. Owner decision required. Desired state: an emulator the
daemon launched is a sim lease the reaper can release, or it is not
still a child at 1.13 cores and several gigabytes a day later.
Evidence: pid 37603 stayed a child of 8201 through this window and
through the 13-hour life Loadmon has, and `Reap` does not see an AVD
that is not an expired or pending lease. Trade-off: reaping an
emulator a person started outside a lease would kill their session.
The test that pins the limit is a lease that expires and an emulator
that is gone, and an emulator spyder did not launch that is still
running. 🎯T190 already says an unleased running emulator is
reported, never stopped. This does not open a second lease system.
It asks whether a qemu this daemon spawned, and which is not on
that book, is an exception.

## Not findings

- The adb server supervisor blocks in `host:track-devices`. It execs
  `adb` when the server dies, not on a timer.
- The development-policy loop is 2 seconds
  (`internal/devpolicy/controller.go:14`) and returns before any USB
  read when `Peers()` is empty (`:125`). No USB-proof line appeared
  in this window's log.
- The sim-lease reaper's 30-second tick (`ReapInterval`) releases due
  leases and does not list simulators otherwise. Four `simctl`
  children is the lower bound of the ten `sim_leases` requests, which
  do list.
- Usbmux attach and detach is a listener (`StartDeviceListeners`),
  not a poll. The wedge's own 30-second `ioreg` is a poll of a kernel
  table that does not notify. The duplicate in host Wi-Fi is the
  finding.
- Battery history growing at 1.6 MB per hour is the series the product
  writes. The log line per census is 150 kB per hour of log, mostly
  those lines and the tunnel child's connection chatter. Dropping the
  Info line is a small mechanical change only if that line is not an
  audit someone reads. It is not ranked as its own target.
- `memguard` samples the heap every 2 seconds. That CPU sits inside
  the 32.6 and was not separated.
- The service-pool sweep evicts idle go-ios connections on a timer
  (`internal/goios/pool.go:290`). It does not census devices.
- Ten short `spyder` children of the daemon, each seen once. What
  they were was not identified.

## Seen, not examined

Write amplification in hour 3 (272 MB logical, against about 10 MB in
every other hour) belongs to the write-path lens if it recurs. The
power-policy lines (9 failed GetDevice stops, 3 stops aimed at a path
that is not a device) are a wrong-target bug, not an idle-cost
finding; the paths are not copied here. `player/` was not read.

## Unmeasured

- Idle beside the installed daemon, on another port and a copy of the
  data directory.
- A no-device, no-client idle. This window had clients on `:3030`,
  an adb connection, the tunnel, `sim_leases` traffic, attached
  devices, and the qemu child.
- Three separate runs. The spread above is this run's minutes and
  10-minute windows.
- A 4-hour soak started for this pass. The 12.93-hour Loadmon series
  is the slope that was available.
- Slope over days, and earlier lives of the process. Loadmon's minute
  rows cover this life, which began at 05:57 on 9 December 2026.
- Context switches. `ps` did not print them.
- True `devicectl`, `adb`, and `xcrun` spawn counts above the
  0.5-second poll. The census count is the log, 392 per hour. The
  unlogged `lockState` execs are not in that count.
- How the 183 reaped CPU-seconds per hour split across `adb`,
  `devicectl`, and `xcrun`.
- The cause of the 8.4 MB per hour slope.
- What the ten short `spyder` children were, and which client sent
  the ten `sim_leases` posts.

## Skipped

No second spyder, no device tool, no adb, no simulator, no lab pool,
by the brief for this pass. The daemon was not restarted. The
measurement pass did not edit `bullseye.yaml`. Intake filed the
targets below.

## Filed

Ratchet 🎯T299. Each candidate depends on it. The locked band is not
tighter than this single window until ten runs, including some under
load, or until a quantity is shown not to move with load. Census
lines per hour and `adb` children per hour are not hermetic bounds.

Mechanical: 🎯T303, a context deadline on every `networksetup` in
`internal/hostwifi/status.go`.

Design, each one owner decision required. Anything that changes how
devices are supervised, leased, or probed is in this list:

- 🎯T300 one iOS census per agent tick. The double list is in the
  source. Reusing it changes what `Probe` reads, which 🎯T170
  refused for a finished census.
- 🎯T301 no `devicectl` for a phone with no owner and no runner.
- 🎯T304 `cacheTTL` longer than 60 seconds only inside a bound the
  owner picks. Handshake bytes stay. Not tagged security: spyder's
  stream and pigeon framing are a separate queue, and this target
  does not touch them.
- 🎯T305 host Wi-Fi reuses the wedge monitor's last `IsWedged`, so
  `ioreg` runs once per 30 seconds.
- 🎯T302 footprint slope much tighter than 8.4 MB per hour, after a
  cause is named. No patch until then.
- 🎯T306 a daemon-launched emulator is a lease the reaper can
  release, or it is not still a child. 🎯T190's "unleased, never
  stopped" stands unless the owner says this qemu is an exception.

Not filed: the three Android list loops (finding 2). No target
changes the wire framing, so none is tagged security.
