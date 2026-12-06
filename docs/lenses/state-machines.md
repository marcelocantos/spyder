# State machines lens — spyder

Date: 2026-12-06. Lens: state-machines, version 1. Product kind: daemon
(HTTP MCP plus CLI, dashboard, and a supervised iOS tunnel). The lens
applies: spyder owns device sessions, subprocess supervisors, leases,
and workflow runs.

Mode: analysis only. No product code changed. The targets below were
filed afterwards; see Filed.

## Baseline

By reading the tree at `3e9528d7` on
`filler/lens-state-machines-2026-12-06`. No build, no test run, no
daemon. These numbers are source counts, so there is no run-to-run
spread. Every count is marked with the file and line it was read from.
`make test` (Makefile:104) is `go test ./...` plus Darwin wire checks.
There is no hosted CI (CLAUDE.md). That `go test` is the gate a
ratchet would lock into.

Representable means the product of the fields' value counts as the
struct can hold them. Legal means the states the surrounding comments
and writers treat as designed. Payload fields (ids, timestamps, error
strings, pids) are not multiplied in, except where a zero-vs-set pid
or pointer is itself a mode.

## Lifecycles

### 1. Health entity — explicit machine, incomplete table

`internal/health/model.go`. One `State` string per entity (lines
32–40): healthy, degraded, recovering, needs_attention,
absent_expected, absent_unexpected. Six legal values. The type is a
defined string, so any other string is representable. Other fields on
`entity` (lines 72–79): policy, attempts, lastProbe, evidence ring.
Attempts is a counter, not a second mode.

Mutation sites, all in this file: `Register` (153), `Observe` (182),
`RecoveryStarted` (220), `RecoveryFailed` (243), `RecoverySucceeded`
(269), `MarkAbsent` (284), `MarkNeedsAttention` (310). Seven writers,
one package, under one mutex.

Events an exhaustive table would name: Observe(true), Observe(false),
RecoveryStarted, RecoveryFailed, RecoverySucceeded,
MarkAbsent(expected), MarkAbsent(unexpected), MarkNeedsAttention.
Six states times eight events is 48 pairs. `RecoveryFailed` (243–264)
also branches on `MaxAttempts` (give up, stay recovering, or return
to degraded).

Tests, by reading `internal/health/model_test.go`: nine `TestModel_*`
functions (lines 59, 93, 138, 166, 197, 259, 285, 334, 361). They
walk one happy path, exhaustion, absence, "observe does not escalate",
and `MarkNeedsAttention`. No function enumerates the 48 pairs.
`RecoverySucceeded` (269–278) always fires a transition, including
Healthy to Healthy. That pair is not named in the test file.

Git, `internal/health/model.go`: introduced in `96a9ac51` (🎯T90);
`e7811a12` added the host Wi-Fi row's use, not a new state.

`health.Supervisor` (`internal/health/supervise.go:84`) is a single
goroutine per process: start, probe, restart, stop on cancel. It
does not keep a second state enum; it calls the model. Not a separate
finding.

### 2. iOS tunnel ownership — flags, eight combinations

`internal/iostunnel/supervisor.go` `Supervisor` (lines 56–68):
`cmd *exec.Cmd` (nil or set), `adoptedPID` (0 or not), `released`
bool. Representable: 2 × 2 × 2 = 8. Legal modes read from
`AdoptOrphan`, `Start`, and `Stop`: idle (all clear), own child,
adopted orphan, released (left running for the next daemon). Four.

`AdoptOrphan` (150–153) refuses when `cmd` or `adoptedPID` is already
set. `Alive` (210–217) prefers `adoptedPID` whenever it is non-zero
and does not consult `cmd`. A representable `cmd` plus `adoptedPID`
pair is therefore reported as the adopted pid only. `Stop` (314–316)
returns immediately when `released` is set and does not clear `cmd`
or `adoptedPID`.

Restart itself was moved to `health.Supervisor` (comment at 54–55,
reap goroutine at 288–290). `internal/daemon/tunnel_takeover.go:33`
is a miss-counter (`tunnelTakeoverMisses` at line 27) waiting for
someone else's registry to go away, then it calls start. Two
consecutive misses, not a stored phase.

Git, `internal/iostunnel/supervisor.go`: `bcb26132` (🎯T84 registry
supervision), `15dee9c4` (🎯T236 leave the tunnel up across restart),
`b95f4b9e` (runwda reappear shares this history). `89aa83b5` (🎯T193)
is the takeover waiter. Tests by reading: `supervisor_test.go` has
`TestSupervisor_ManagedProcessRestart` (24) and
`TestSupervisor_AliveFalseWhenRegistryWedged` (103);
`adopt_test.go` has three tests (63, 87, 99). None lists the eight
field combinations.

### 3. XCTest agent supervisor — enum plus eight booleans

Security-sensitive (authorization and UI-automation consent). Reported
here, not proposed for change.

`internal/agent/agent.go`. `Condition` (lines 32–47) has twelve
values: startup, ready, idle, authorization_lost, locked,
disconnected, reconnected, rebooted, agent_failure, consent_required,
consent_pending, retry_exhausted. `machine` (180–199) also stores
eight booleans: `healthy`, `autRunning`, `lease`, `host`, `ready`,
`pending`, `idle`, `recovered`, plus `consent` nil or set.
Representable condition × bools × consent: 12 × 2^8 × 2 = 6144,
ignoring `attempts` (capped by `MaxAttempts`, line 26, default 3).
The comments treat `Condition` as the one supervision state (line 29).
`ready`, `pending`, `idle`, and `recovered` are written beside it
(`applyLocked` 488–519, `advance` 559–594, `idleLocked` 400–431,
`notePending` 599–609). `idle` is set true (401) before `condition`
becomes `CondIdle` (425), across an unlocked effect window (404–415).

Condition assignments in this file: 249, 425, 490, 524, 578, 600,
616, 633, 647, 659, 688, 691, 698. Thirteen sites, one file.
`advance` is a pure-enough switch (eight cases, 566–593, plus the
boot-id return at 560) but it is not a table, and handlers
(`Ensure`, `Tick`, `Idle`, `NoteTether`, `Reconnect`, `Apply`) each
decide whether to call it.

`runnerHold` in `internal/device/ios_agent.go` (107–124) is the host
side of the same consent lifecycle: `launching`, `pending`,
`expired`, `adopted`. Four booleans, 16 combinations. Writers in
`ios_agent.go` (895–896, 934, 975–976) and
`ios_agent_devicekit.go` (293, 306, 309, 342, 362). Same security
boundary. Not proposed.

Tests, by reading `internal/agent/agent_test.go`: 21 tests (lines
99 through 717). `TestSupervisor_ConditionsAreBounded` (258–281)
tables 9 rows and 8 of the 12 conditions. Idle, ready,
retry_exhausted, and consent_pending are covered by other tests, not
by a cartesian (condition, observation) table.

Git, `internal/agent/agent.go`: `902b84f0` (ready on a failed lock or
reboot), `a3e3c9f6` (recovery after USB reconnect), `5f422059`
(consent pending must stay owned), `20dc53b8` (attempt budget).
Repeated fixes that added conditions and flags.

### 4. runwda automation phase — string, written from handlers and a getter

`internal/device/runwda.go`. Four phase constants (lines 23–26):
absent, starting, ready, failed. `runwdaDev.phase` is a plain string
(227), so any string, including empty, is representable. Beside it:
`deviceUp` and `looping` (231–232). If phase is restricted to the
four constants plus empty, representable is 5 × 2 × 2 = 20, plus
`attempts`. Legal combinations the writers actually produce: absent
while down or unidentified, starting while `looping`, ready while
`deviceUp` and not looping, failed while up. About four. Ready while
down, and starting while not looping, are representable and not
named as legal.

`decideRunwda` (177–215) is a pure function with nine returns (179,
182, 185, 188, 195, 202, 205, 208, 210). Phase is also assigned
outside it, ten sites: 288, 294, 310, 323, 341, 347, 468, 510, 555,
566. The last two are inside the publish/read path: a ready runner
observed while the stored phase is not starting is rewritten to
ready (554–555), and a ready phase whose runner died is rewritten
to failed (562–566). A read changes the phase.

Tests, by reading `internal/device/runwda_test.go`:
`TestRunwdaReappear` (23) has five subtests (26, 63, 106, 162, 181)
driving the host. Nothing calls `decideRunwda` directly. Five
scenarios against nine returns.

Git, this file: `b95f4b9e` (bring the session back on reappear),
`2f8eda2a` (log a failed attempt before replacing it), `bb889aec`
and `4d11937a` (🎯T175 / 🎯T233, keep automation across restarts).
Three behaviour fixes on one lifecycle.

### 5. usbmux wedge episode — two booleans

`internal/wedge/monitor.go` `wedgeState` (95–103): `inEpisode`,
`attempted`, and `since`. Two booleans: 4 combinations. Legal, from
`reconcile` (181–268): clear (both false, `since` zero); in episode,
not yet attempted (confirm window, 248–251); attempted once
(267–268). `attempted && !inEpisode` is representable. Clear (223–225)
resets both together. Tunnel-start class (183–206) sets `inEpisode`
and, on the rising edge, `attempted`, then returns without the
confirm window.

The comment at 116–122 records the old behaviour: one kill every two
minutes for as long as the wedge persisted, replaced by once per
episode (🎯T72.5). The comment at 38–44 records three later days
(2026-11-17, -18, -23) where a short mismatch killed usbmuxd and
took down every other device; `confirmWindow` is 25s (44).

Tests, by reading: `TestReconcile_SingleAttemptPerEpisode` (monitor_test.go:74),
`TestReconcile_TransientMismatchNeverKills` (106),
`TestReconcile_PersistentMismatchNeedsAMissingDevice` (134),
`TestReconcile_TunnelStartLadder` (tunnel_ladder_test.go:14). Four
scenarios, not a table of the four boolean pairs.

Git, `internal/wedge/monitor.go`: `1a41ab4a` (auto-recover),
`4237c9af` (tunnel self-heal), `4d11937a` (confirm window / 🎯T233),
`ef15cccc` (test race). Repeated fixes on one episode.

### 6. Host Wi-Fi episode — three booleans, same shape as the wedge

`internal/hostwifi/monitor.go` `episodeState` (55–59): `inEpisode`,
`attempted`, `declined`, plus `consecutiveBad`. Three booleans: 8
combinations. `clearEpisodeState` (217–220) clears all three.
`reconcile` (150–177) sets `inEpisode`, then returns on `declined`
or `attempted`, else sets one of those. Legal phases read from that
control flow: idle, prompting, attempted, declined. Four of the
eight. `TestReconcile_UserDecline` (monitor_test.go:55) asserts
declined and not attempted at line 74. `TestReconcile_SingleBouncePerEpisode`
(14) asserts one bounce. No table of the eight pairs.

Git, this file: `e7811a12` (added), `80135272` (detection input
changed), `7729d73b` (gofmt). Short history. The duplication with
wedge is the finding, not a pile of fixes.

### 7. adb server supervisor — second restart loop

`internal/adbserver/adbserver.go`. `Supervisor` (62–68) stores no
phase. `Run` (84–119) keeps `backoff` and `first` on the stack:
track, drain until the server dies, `restart`, or start quietly on
the first miss, then exponential backoff from `retryMin` to
`retryMax` (36–38, 113–118). That is a reconciler-shaped loop, and
it is a second copy of what `health.Supervisor` already does for the
tunnel. It does not register a `health.Model` entity.

Git: `60ae5798` (🎯T194.5) only, on this file. One introduction, no
later stuck-restart fix in the log of this file.

### 8. Development-policy controller — reconciler

`internal/devpolicy/controller.go`. `Reconcile` (121) loads desired
flags, proves USB, and dispatches one peer at a time (`inFlight`,
73–84). `Status` (24–39) is the last observation (configured,
applied, lease expiry, error), not a mode enum. Session overrides
(`session.go` 67–126) are lease rows keyed by device and bundle.
This is the shape the lens asks for. Not a candidate.

### 9. Battery drain — pure classifier, edge effect outside it

Four states in `internal/device/power.go` (155–158): ok, at_risk,
critical, recharging. `Held` (176–177) is critical or recharging.
`battery.Assess` (`internal/battery/drain.go:62`) is a pure function
of points. Enforcement is not in that function: `afterBatteryTick`
(`internal/mcp/power_policy.go:194`) starts `stopApps` only when the
published state changes to critical. A restart re-derives the trend
from history (`seedLevels`, 209). Six tests in
`internal/battery/drain_test.go` (26, 35, 43, 64, 72, 88), including
critical then recharging then released. Not a candidate. The hold
rule is already one function.

### 10. Verify run — literal "running" plus step maps, cleanup plan

`internal/verify/status.go` names six run statuses (11–19): passed,
investigate, failed, aborted, prepared, staged. Eight step statuses
(21–28): ok, failed, skipped, running, pending, waiting_human,
aborted, deferred. `Run.status` is a plain string.
`newRun` sets it to the literal `"running"` (engine.go:134), which
is not one of the six constants. That literal is compared again at
engine.go:408, verifynow.go:66 and 100, report.go:122, retain.go:279,
events.go:18.

Per step, `Run` also keeps `okIDs`, `skipIDs`, `passed`, and
`deferred` (engine.go:43–46) beside `stepStatus` (47). A step can
be recorded in a bool map and in `stepStatus` independently.
Representable step status is any string; legal is the eight
constants. Representable run status is any string; legal is the six
constants plus the untyped running literal (seven).

`finish` (engine.go:1249–1278) is a plan: cancel, run every cleanup
step, and then rewrite a passed or prepared status to investigate
if cleanup failed (1261–1263), or to failed if the event log errored
(1273–1274). Two writers of `r.status`: 1278 and 1342.

Tests cover many finished statuses (`engine_test.go` asserts
passed, investigate, aborted, prepared across the file). Nothing
enumerates (run status, finish event) or the step-status set against
the four bool maps.

Git, `internal/verify/engine.go`: `cecf3208` (stop apps on every
exit), `3cd050f9` and `0ae1d2a0` (unattended prepare), `a99dea01`
(Verify now, the staged status), `4d11937a` (fix verify alongside
automation restart). Statuses accumulated one feature at a time.

### 11. Simulator pool tier — enum, acquire is a plan

`internal/pool/pool.go`. `Tier` (27–36) has three values: available,
running, reserved. The type is a string, so other values are
representable. Assignments of `inst.Tier`: 467 (`markReserved`),
499 (`Release` to running), 946 (`bootInstance`), 974
(`shutdownInstance`). Four sites, all in this file, all under
`p.mu` except the linger callback which takes the lock (529).

`Acquire` (415–460) mints, boots, then marks reserved. `mintInstance`
inserts the instance at available and returns only after the sim or
AVD exists (920). `bootInstance` on failure (930–934, 938–942)
returns the error and leaves `Tier` at available. `Acquire` then
returns the error (454–455) without deleting that instance. The
device is on disk and in the map; the caller sees failure. A later
acquire can pick it up via `pickAvailable`. That recovery is
accidental, not a recorded desired state. `markReserved` logs and
continues if the ledger write fails (480–481): memory says reserved,
restart can forget the hold.

Git, this file: `a1b8b59e` (ledger and adopt), `1b74d009` (demand
only). No stuck-tier fix in the recent log of the file. The partial
mint is structural, not a repeated commit theme.

### 12. Simulator lease — action enum and a reaper

`internal/simlease/simlease.go`. `Action` (37–46): created, booted,
already_running. `Lease.Pending` (81–84) and `LastError` (86) sit
beside it. Three actions times pending or not is 6. The comment says
pending means acquire died mid-create or mid-boot; the reaper undoes
the recorded action. `Release` undoes that same action (package
comment, lines 8–9). Tests in `simlease_test.go` include undo (160),
reap across restart (230), and pending from a dead daemon (339).
This is already "remember what you did, converge on release". Not a
candidate. Persisted shape: a change would be design, and the bug
history of the file is the introduction (`f58e3a9c`, `5961784c`),
not repeated stuck leases.

### 13. Reservations — one row or none

`internal/reservations/reservations.go` `Reservation` (35–41):
device, owner, expiry, note, created. Live means present and
`now.Before(ExpiresAt)` (`Acquire`, 146). No second flag. A single
expiry describes the lifecycle. Not a finding (lens: a two-state
lifecycle a presence check describes).

### 14. Run directory — open or closed

`internal/runs/runs.go` `Run.ClosedAt` (58) is nil or set. `OpenWith`
(129) and `CloseWith` (232) are the writers that matter.
`UpdateProvenance` rejects a closed run (198–199). Not a finding.

### 15. Log capture session — independent facts, not modes

`internal/logcapture/session.go` `Session` (98–104):
`durableTruncated`, `incomplete`, `cancelled`, `readerReaped`. Four
booleans, 16 combinations. They record independent facts about one
capture (truncation, parse gap, cancel, reader exit), and the
lifecycle itself is start (`Start`, 225) then stop or TTL
(`Stop`, 329; sweeper). Not treated as mutually exclusive phases.
Not a finding.

### 16. Recording registry — start or stop

`internal/recording/recording.go` `Start` (79) and `Stop` (116).
One session per device. Not inspected past those signatures. Not a
finding on that evidence.

## Security-sensitive, reported only

Not proposed for change.

- XCTest agent `Condition` and `runnerHold`, including consent and
  authorization. Section 3 above. Same numbers, no target.
- App-channel session and listener. Wire protocol.
  `internal/appchannel/session.go`: `Session.closed` (112),
  `Listener.stopped` and `lan` (676–677). `Start` (751), `Stop`
  (858), `Session.Close` (330).
- Pigeon pairing and backend registration.
  `internal/pigeonback/pairing.go` (`decision` channel, 68) and
  `backend.go` (`registered`, 85).
- Ship signing and store publish.
  `internal/ship/lane.go` `LaneClass` (14–19) classifies a fastlane
  action before exec. `internal/ship/codesign.go` records signed or
  not. Classifier and signing, not a lifecycle to rewrite here.
- go-ios service pool (`internal/goios/pool.go`) caches lockdown and
  DTX connections. Wire. Not opened for this pass beyond the
  `Acquire` / `Close` signatures (93, 260).

## Rank

Ranked by how far representable sits from legal, how many places
write the phase, and how often git has already come back to that
lifecycle. Security-sensitive lifecycles are excluded from the rank.

1. runwda phase. Ten write sites plus a getter that writes; nine
   undecided returns; three fix commits (`b95f4b9e`, `2f8eda2a`,
   `4d11937a`).
2. Tunnel ownership. Eight representable field combinations, four
   legal modes, and `Alive` ignores `cmd` when `adoptedPID` is set
   (`supervisor.go:215`). History `bcb26132`, `15dee9c4`, `89aa83b5`.
3. Wedge and host Wi-Fi episodes. Same once-per-episode flags, two
   implementations. Wedge's own comments document a harmful retry
   and three days of collateral kills (`monitor.go:38–44`,
   `116–122`).
4. Verify run status. Untyped `"running"`, four bool maps beside
   `stepStatus`, and `finish` rewriting the status after a cleanup
   plan.
5. Pool acquire. Mint is committed to the map before boot; boot
   failure leaves the sim behind (`pool.go:450–456`, `920`,
   `930–934`).
6. adb server loop. A second backoff supervisor beside
   `health.Supervisor`, introduced once (`60ae5798`).

## Targets to file

Ratchet first; each candidate depends on it. Acceptance
is a measured direction from the baseline in this file. `make test`
must run the new tables (`go test ./...`, Makefile:104).

### Ratchet — characterisation and transition tables

Mechanical gate, not a behaviour change. Before any rewrite of the
candidates below, add table tests that drive today's code and record
the resulting state and effects:

- `health.Model`: every pair of the six states and the eight events
  listed in section 1, including the `MaxAttempts == 0` branch of
  `RecoveryFailed`. 48 named rows, plus that branch.
- `decideRunwda`: one row per current return (nine, lines 179–210),
  asserting phase, `Start`, `Stop`, attempts, and next due.
- Wedge `reconcile` and hostwifi `reconcile`: one row per legal
  episode phase and the event that enters and leaves it (clear,
  rising edge, confirm window not elapsed, kill once, decline).
- `Run.finish`: the status rewrite rules at engine.go:1261–1274
  (passed plus cleanup failure, prepared plus cleanup failure, log
  error, verify-now skip).
- iOS tunnel: the four legal ownership modes, and the assertion that
  `cmd != nil && adoptedPID != 0` does not occur after `Start`,
  `Stop`, `AdoptOrphan`, or `Release`.

The tables lock the baseline counts (six health states, seven health
mutators, four runwda phase constants, ten runwda phase assignments,
nine `decideRunwda` returns, eight tunnel field combinations, four
wedge boolean combinations, eight hostwifi boolean combinations,
seven verify run statuses counting the literal). A new state, return,
or phase assignment without a new row fails `go test`. Tolerance is
zero: these are source counts, not timings. No product transition
changes in this target.

### Candidate — runwda phase has one writer

Mechanical. Move the ten phase assignments into the transition that
`decideRunwda` already is, including the two writes on the read path
(555, 566), with the characterisation table proving the same plans.
`runwdaDev.phase` becomes the four-value phase, not a free string.
Acceptance: phase-assignment sites outside that function are 0, from
10; `decideRunwda` returns stay 9 unless a row is added on purpose;
`TestRunwdaReappear`'s five subtests still match the table. Gives up
nothing if the table matches. The test that pins it is the ratchet
table plus the existing five subtests.

### Candidate — tunnel ownership is one mode

Mechanical. Replace `cmd` / `adoptedPID` / `released` with one mode
(idle, child, adopted, released) so the eight combinations cannot be
stored. `Alive` reads that mode. Acceptance: representable ownership
combinations are 4, from 8; `Alive` cannot prefer a dead adopted pid
over a live child because both cannot be stored. Trade-off: none for
the protocol. Adoption and release stay as they are. Pinned by the
ratchet's four mode rows and `adopt_test.go`.

### Candidate — wedge episode is a phase

Mechanical. Replace `inEpisode` and `attempted` with a three-value
phase (clear, confirming, attempted). `since` stays data on
confirming. Acceptance: representable episode combinations are 3,
from 4; confirm-window and once-per-episode behaviour match the
ratchet rows. Trade-off: none. Does not change when usbmuxd is
killed.

### Candidate — host Wi-Fi episode is a phase

Mechanical. Replace the three booleans with a four-value phase
(idle, prompting, attempted, declined). `consecutiveBad` stays a
counter. Acceptance: representable boolean combinations are 4, from
8; `TestReconcile_SingleBouncePerEpisode` and
`TestReconcile_UserDecline` match the table. Trade-off: none. Does
not change when Wi-Fi is bounced.

### Candidate — one episode type for wedge and host Wi-Fi

Design. Owner decision required. The two phases above are the same
machine (idle, in progress, acted, and for Wi-Fi also declined)
implemented twice, with separate backoff stories (wedge kills at
most once; host Wi-Fi prompts at most once). Sharing one type would
make the next "only once per episode" fix land in one place.
Trade-off: a shared type hides a real difference (confirm window and
missing-device corroboration exist only on the wedge). Evidence: the
wedge comments at monitor.go:38–44 and 116–122, and the parallel
fields at wedge `wedgeState` (95–103) and hostwifi `episodeState`
(55–59). Do not do this as part of the mechanical phase change.

### Candidate — Verify run status is a closed set

Mechanical. Add a running constant next to the six in status.go and
use it at engine.go:134 and at the six literal comparisons listed in
section 10. Do not change `finish`'s rewrite rules. Acceptance: no
remaining `"running"` literal under `internal/verify/`; the legal run
statuses are 7 named constants, from 6 constants plus one literal.
Pinned by the `finish` rows in the ratchet.

### Candidate — Verify step state and cleanup

Design. Owner decision required. Collapse `stepStatus` and the four
bool maps (`okIDs`, `skipIDs`, `passed`, `deferred`) into one step
state, and replace `finish`'s cleanup sequence with a reconciler that
can be rerun after a crash mid-cleanup. Evidence: the maps at
engine.go:43–47 and the rewrite at 1249–1278; statuses added across
`cecf3208`, `3cd050f9`, `a99dea01`. Trade-off: cleanup becomes
observable and idempotent, and a rerun can stop an app twice. The
test that would pin the limit is a kill between two cleanup steps
and a second `finish` that still reaches the same terminal status.
Changes which writes exist, so it is not mechanical.

### Candidate — pool acquire converges

Design. Owner decision required. `Acquire` is mint, then boot, then
reserve (pool.go:450–457). A failed boot leaves an available instance
and a device on disk (920, 930–934). A ledger failure leaves memory
reserved and the file unchanged (480–481). A desired tier plus one
idempotent step would survive both. Trade-off: acquire takes one
loop iteration per step instead of one call, and the ledger becomes
the desired state, which is a persisted-state change. Evidence is
structural; the git log of this file does not show a repeated
stuck-tier fix. The kill-and-rerun test is: fail `SimBoot` after
`SimCreate` and assert the next acquire either reserves that device
or deletes it, and never creates a second one.

### Candidate — adb server uses the health supervisor

Design. Owner decision required. `adbserver.Supervisor.Run`
(adbserver.go:84–119) reimplements backoff (`retryMin` / `retryMax`,
36–38) instead of `health.Supervisor`, which already supervises the
tunnel. Folding it in would put the server's up and down in the
health model and delete the second policy. Trade-off: the track-devices
connection is the observation, and `OnRestart` (the reverse-mapping
restore) has to stay a single effect of the recovery transition, not
a second loop. Evidence: one introduction (`60ae5798`) and the
tunnel comment that restart belongs to `health.Supervisor`
(iostunnel/supervisor.go:54–55). No repeated adb-restart bug in this
file's log, so this waits on the owner.

## Counts

Mechanical candidates: 5 (runwda writer, tunnel mode, wedge phase,
host Wi-Fi phase, Verify running constant). Design candidates: 4
(shared episode, Verify step and cleanup, pool acquire, adb on the
health supervisor). Ratchet: 1, filed before any of them. Agent,
app channel, pigeon, ship signing, and the go-ios service pool are
reported and have no target.

## Seen, not examined

Steady-state cost of the 30s wedge poll (wedge/monitor.go:28) and the
30s host Wi-Fi poll (hostwifi/monitor.go:18), and the adb
track-devices connection. That is the steady-state lens. Disk cost of
reservation and run manifests is the write-path lens. `player/` was
not read. Framework-owned HTTP connections in the MCP server were not
treated as a spyder lifecycle.

## Skipped

No binary was built and no test was executed, by instruction for this
pass. The numbers above are from source and `git log` only.

## Filed

Ratchet 🎯T272. Each candidate depends on it.

Mechanical: 🎯T276 runwda one writer (same lifecycle as 🎯T167, 🎯T233,
🎯T175; those stay the recovery targets). 🎯T278 tunnel one mode (🎯T236,
🎯T193, 🎯T84, 🎯T90.5.1 stay the keep-up and supervision targets).
🎯T281 wedge phase (🎯T233, 🎯T99.4, 🎯T68.2, 🎯T72.5 stay the kill
policy). 🎯T274 host Wi-Fi phase (no existing episode target; 🎯T260
is device LAN Wi-Fi, a different lifecycle). 🎯T279 Verify running
constant.

Design, each description stating "Owner decision required (design)":
🎯T277 shared episode type. 🎯T280 Verify step state and cleanup.
🎯T275 pool acquire (not 🎯T245 or 🎯T246). 🎯T273 adb server on
health.Supervisor (🎯T194.5, 🎯T90.5, and 🎯T90.5.1 stay the ownership
targets).

Not filed: reservations (section 13; durable hold stays 🎯T249).
XCTest agent and runnerHold, app channel, pigeon, ship signing, and
the go-ios service pool stay reported, with no target.
