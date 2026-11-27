# Test honesty audit — 2026-11-28

Integrator 40 intake: filed 🎯T243–🎯T252 through Bullseye MCP for G1,
G2 and findings 1–8, one target each. This is reading evidence, not a run.
Finding 9 is low severity and outside this intake. The suggested timestamp
key and adb stdout banner require captured tool evidence; neither is a
confirmed product defect. Finding 7's recommendation to only delete the
skips is insufficient: `android_input.go:30,61` itself checks `LookPath`
before the injected command. The target requires an isolated lookup or
fixture executable too. Partial laptop attestations are explicitly allowed
by repository policy; G2 requires honest release coverage rather than a
blanket ban on partial reports. No device or installed service was run.

Audit kind: `tests`. Repository: spyder, branch `filler/audit-tests-2026-11-28`.
Every finding below is **by reading**. Nothing was compiled, and spyder, adb,
simctl, devicectl, and the Pueue `lab` group were not run. Where a claim
needs a run, the command is given and left unrun.

Focus asked by the coordination thread: fakes of adb, devicectl, and simctl,
and of the lease and reservation stores, against the real tools; and which
suites any gate actually runs.

## What the gates run

There is no `.github/` workflow. `scripts/hooks/` does not exist.
`scripts/check-test-report-fresh.sh` says it is used by
`scripts/hooks/pre-push`. That file is not in the tree. A push runs no
spyder test.

| Gate | What it executes | Device or sim? | Can it fail when those tools are wrong? |
|---|---|---|---|
| `make test` | `go test ./...` plus the pinned go-ios `installationproxy` tests. The next line is meant to run `check-wire` on Darwin. | Only if `SPYDER_LIVE_*` is already set in the environment. Skips count as success. | Player wire: no, see finding G1. Live device and sim: no, unless the engineer exported the env vars. |
| `make bullseye` | `gofmt`, `go vet`, two `go build`s, the same `go test` as `make test`, the same Darwin `check-wire` line, then a dirty-tree warning that still exits 0. | Same as `make test`. | Same as `make test`. |
| `make pre-release` | `bullseye`, then `scripts/check-test-report-fresh.sh`. It does not run tests itself. | No. | Accepts `TEST-REPORT.json` `overall` of `pass` or `partial`. A report whose device and sim suites were skipped is fresh. `player/` is not a freshness path. |
| `make test-report` | Writes `TEST-REPORT.json`. Suites: `go-unit`, optional `govulncheck`, `player-wire` on Darwin, `live` if `SPYDER_LIVE_UDID` is set, `live-sim` if `SPYDER_LIVE_SIM_RUNTIME` is set, `live-appraise` if `SPYDER_LIVE_APPRAISE_DEVICE` is set. | Live tiers shell out to real devices and simulators. Default is to skip them. | A skipped suite does not fail the report. `overall` becomes `partial`, which `pre-release` allows. |
| `make test-integration` | Prints a line and exits 0. | No. | No. |
| `make test-live-*` | One named test each, and only when the operator exports binaries, UDIDs, or webhook files. | Yes, when invoked. | Not called from `test`, `bullseye`, `pre-release`, or `test-report`. |

`go test` treats `t.Skip` as success. Every `*_Live` test skips when its env
var is unset. The default laptop gate is green with every device and
simulator test skipped.

Confirm G1 without running the suite (unrun):

```bash
make -n test
```

The printed recipe must contain `check-wire` on this Mac. Today the
Makefile uses Make's `$(uname -s)`, not the shell's.

---

## Findings

### G1. `make test` and `make bullseye` run the player wire oracle on Darwin

Severity: high. The player wire oracle is the only check that the stream
glass matches the engine header. A broken glass still passes the gate the
release path calls (`pre-release` → `bullseye`), and `player/` is not in
the freshness path list, so a player-only change does not even demand a
new `TEST-REPORT.json`.

File: [Makefile:105](Makefile:105) and [Makefile:133](Makefile:133).

```make
@if [ "$(uname -s)" = Darwin ]; then $(MAKE) check-wire; fi
```

Make expands `$(uname -s)` before the shell runs. This file never sets a
Make variable named `uname`, and `uname` is not a Make function. GNU Make
either expands that reference to empty, so the shell sees
`[ "" = Darwin ]` and skips `check-wire`, or it rejects the unknown
function and `make test` does not parse. Neither result runs the oracle.
Confirm which one this Mac's Make does with the unrun `make -n test`
above. `scripts/test-report.sh` lines 102–106 use bash `uname -s` and do run
the oracle, but only when someone runs `make test-report`, and
`pre-release` does not.

`scripts/check-test-report-fresh.sh` lines 50–64 watch `internal/`, a few
bridge paths, top-level `*.go`, `Makefile`, `go.mod`, `go.sum`, and
`scripts/`. They do not watch `player/`. A change confined to the C++ glass
leaves a previous attestation fresh.

Smallest honest change:

```make
	@if [ "$$(uname -s)" = Darwin ]; then $(MAKE) check-wire; fi
```

Apply that at both lines. Add `player/` to `source_paths` in
`scripts/check-test-report-fresh.sh`.

### G2. The release attestation stays green when the device, sim, and vulnerability suites do not run

Severity: high. spyder's product is leasing real phones and simulators.
The gate that ships (`make pre-release`) never starts them, and it accepts
an attestation that recorded them as skipped.

`scripts/test-report.sh`:

- Lines 91–91 clear six `SPYDER_LIVE_*` names for `go-unit`, then run
  `go test ./...`. They do not clear `SPYDER_LIVE_SIM_RUNTIME`,
  `SPYDER_LIVE_ANDROID`, `SPYDER_LIVE_ANDROID_SERIALS`,
  `SPYDER_GE_TILTBUGGY`, `SPYDER_LIVE_BINARY`, `SPYDER_NOTIFY_LIVE`,
  `SPYDER_AGENT_RECONNECT_LIVE`, `SPYDER_TEST_CHROME`, or
  `SPYDER_LIVE_MODEL`. Setting `SPYDER_LIVE_SIM_RUNTIME` to enable the
  `live-sim` tier also lets `TestBootLeavesCallServicesStopped_Live` boot
  a simulator inside `go-unit`. The comment on lines 86–90 says the unset
  list exists to prevent that.
- Lines 95–98: if `govulncheck` is not on `PATH`, the suite is
  `skipped`, not failed.
- Lines 112–135: `live`, `live-sim`, and `live-appraise` skip when their
  env vars are empty.
- Lines 144–147: any skip with no failure yields `overall=partial`.

`scripts/check-test-report-fresh.sh` lines 23–30 accept `partial`.
`scripts/check-test-report-govulncheck-suite.sh` greps `test-report.sh` for
the strings `run_suite govulncheck` and `run_suite_skipped govulncheck`.
The ratchet passes when the skip path exists. It does not run a scan, and
it fails closed only if someone deletes those strings.

`make test` and `make bullseye` do not unset `SPYDER_LIVE_*` at all. A
shell that has them exported drives devices from the "unit" gate. A shell
that does not gets a pass made of skips.

`-run '_Live$'` (test-report.sh line 113) only selects tests whose names
end in `_Live`. These never run in that tier, and no other tier names
them. They skip inside `go test ./...`:

- `internal/mcp/system_alert_live_test.go` `TestSystemAlertLive`
- `internal/mcp/verify_model_test.go` every `*Live` except the two names
  hard-coded for `live-appraise`
- `internal/dashboard/dashboard_smoke_test.go` `TestDashboard_LiveTiltbuggy`
- `internal/mcp/desktop_live_test.go`, `server_factory_live_test.go`,
  `app_channel_usb_live_test.go`
- `internal/streamrelay/stream_live_test.go`
- `internal/daemon/*_live_test.go` (four tests)
- `internal/logcapture/session_live_test.go` (three tests)

`internal/device/ios_agent_live_test.go` is `//go:build agentlive`. No
Makefile target and no `test-report.sh` suite passes `-tags agentlive`.
`TestAgentJourney_Live` is not compiled by any gate.

`scripts/check-wire-ge.sh` lines 19–21 exit 0 when ge's `Protocol.h` is
absent. The player-wire suite can pass without the cross-repo comparison.

Smallest honest change for the unit tier, in `scripts/test-report.sh`:

```bash
unset_live=(
  SPYDER_LIVE_UDID SPYDER_LIVE_UDIDS SPYDER_LIVE_BUNDLE_ID SPYDER_LIVE_WEDGE
  SPYDER_LIVE_ANDROID SPYDER_LIVE_ANDROID_SERIAL SPYDER_LIVE_ANDROID_SERIALS
  SPYDER_LIVE_ANDROID_OTHER SPYDER_LIVE_UDID_OTHER SPYDER_LIVE_APPRAISE_DEVICE
  SPYDER_LIVE_SIM_RUNTIME SPYDER_GE_TILTBUGGY SPYDER_LIVE_BINARY
  SPYDER_NOTIFY_LIVE SPYDER_AGENT_RECONNECT_LIVE SPYDER_TEST_CHROME
  SPYDER_LIVE_MODEL SPYDER_LIVE_PROCESS_CANCEL
)
run_suite go-unit "env ${unset_live[*]/#/-u } go test $DEFAULT_TIMEOUT $GO_TEST_FLAGS ./... github.com/danielpaulus/go-ios/ios/installationproxy"
```

And refuse a release attestation that skipped a suite the release claims
to cover. In `scripts/check-test-report-fresh.sh`, after the `overall`
check:

```bash
skipped=$(jq -r '.suites[] | select(.status=="skipped") | .name' "$report")
if [[ -n "$skipped" ]]; then
  echo "check-test-report-fresh: skipped suites, overall=$overall:" >&2
  echo "$skipped" >&2
  echo "  A release attestation may not skip govulncheck, player-wire, live, or live-sim." >&2
  exit 1
fi
```

That will fail today's default report. That is the point: the report is
not evidence those suites ran. Keep `partial` only for a laptop gate that
is not the release gate.

### 1. The pool's Android boot fake returns an adb serial. `emulator` does not.

Severity: high. A caller that believes it holds `emulator-5554` will later
run `adb -s` against a sentence, fail to kill the emulator, and lease a
second one on the next boot. The tests assert the serial is non-empty, so
they pass.

Real function, [internal/simemu/simemu.go:278](internal/simemu/simemu.go:278).
The comment says it waits until the AVD appears in `adb devices` and
returns `emulator-5554`. The body starts `emulator -avd <name>` and
returns immediately:

```go
return name + " (started, serial available via `adb devices` once booted)", nil
```

[internal/pool/executor.go:108](internal/pool/executor.go:108) documents
the same contract and returns that string unchanged.
[internal/pool/pool.go:937](internal/pool/pool.go:937) stores it on
`inst.Serial`. [internal/pool/pool.go:964](internal/pool/pool.go:964)
passes `inst.Serial` to `AVDShutdown`, which runs
`adb -s <serial> emu kill` ([internal/simemu/simemu.go:297](internal/simemu/simemu.go:297)).

The fake, [internal/pool/pool_test.go:106](internal/pool/pool_test.go:106),
returns `emulator-5554`, `emulator-5556`, … and records that serial as
booted. It never fails. `AVDShutdown` of an unknown serial returns nil
([pool_test.go:118](internal/pool/pool_test.go:118)); real `adb emu kill`
returns an error.

Adopt makes this worse. [internal/pool/pool.go:288](internal/pool/pool.go:288)
says `AVDList` has no boot state, so every AVD is adopted as shut down,
and "the next AVDBoot returns the existing serial." The real function
starts another emulator process and does not return a serial. The fake
mints a new serial per call, so a test of adopt-then-acquire cannot see
two emulators.

`TestAndroidAcquireReleaseCycle` ([pool_test.go:730](internal/pool/pool_test.go:730))
only checks `inst.Serial == ""`.

Smallest honest fake, so the existing assertion fails until the product
waits for adb:

```go
func (f *fakeExec) AVDBoot(name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs["AVDBoot"]; err != nil {
		return "", err
	}
	// simemu.AVDBoot does not wait and does not return an adb serial.
	f.booted[name] = ""
	return name + " (started, serial available via `adb devices` once booted)", nil
}

func (f *fakeExec) AVDShutdown(serial string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(serial, "emulator-") {
		return fmt.Errorf("adb emu kill %s: error: no emulator with serial %s", serial, serial)
	}
	for name, s := range f.booted {
		if s == serial {
			delete(f.booted, name)
			return nil
		}
	}
	return fmt.Errorf("adb emu kill %s: error: no emulator with serial %s", serial, serial)
}
```

And in `TestAndroidAcquireReleaseCycle`:

```go
if _, err := fmt.Sscanf(inst.Serial, "emulator-%d", new(int)); err != nil || !strings.HasPrefix(inst.Serial, "emulator-") {
	t.Fatalf("serial = %q, want emulator-NNNN from adb devices", inst.Serial)
}
```

The product change that makes that assertion true belongs in
`simemu.AVDBoot`: poll `adb devices` until a new `emulator-NNNN` line is
in state `device`, with the caller's deadline, and return that serial.
Do not return the status sentence.

### 2. The pool's simctl fake treats boot, shutdown, and delete as infallible memory writes

Severity: high. The pool boots with `xcrun simctl boot`, which returns
before the simulator is up and returns an error if the device is already
booted or still booting. The fake reports `Booted` before `SimBoot`
returns, and delete of a booted simulator succeeds. A pool that shuts an
instance down, fails the real shutdown, and then deletes will leak the
simulator. The tests cannot see the leak.

Real calls:

- [internal/simemu/simemu.go:184](internal/simemu/simemu.go:184) `SimBoot`
  runs `simctl boot`. The comment says an already-booted simulator returns
  an error. It does not wait the way `simctl bootstatus -b` does.
- [internal/simemu/simemu.go:204](internal/simemu/simemu.go:204) `SimDelete`
  runs `simctl delete`. The comment says the simulator must be shut down
  first. Real `simctl delete` refuses a `Booted` device.
- [internal/pool/pool.go:926](internal/pool/pool.go:926) `bootInstance`
  marks the instance running as soon as `SimBoot` returns.
- [internal/pool/pool.go:984](internal/pool/pool.go:984) `destroyInstance`
  ignores the shutdown error (`_ = p.shutdownInstance(inst)`) and then
  deletes. If shutdown failed because the device was still `Booting` or
  `Booted`, the delete fails on the real tool and the instance is already
  removed from `p.instances`.

Fake, [internal/pool/pool_test.go:56](internal/pool/pool_test.go:56):

- `SimBoot` sets state to `Booted` and returns nil, including when the
  state was already `Booted`.
- `SimShutdown` assigns `Shutdown` for any UDID, including one that was
  not in the map, and returns nil. There is no `errs["SimShutdown"]`.
- `SimDelete` removes the UDID even when state is `Booted`.

The simlease fake is a different contract and is closer to the lease
manager's own `Simctl` interface. `XcrunSimctl.Boot`
([internal/simlease/simctl.go:271](internal/simlease/simctl.go:271)) calls
`bootstatus -b` and then `QuietSimAudio`. `fakeSimctl.Delete` does refuse
a `Booted` device ([simlease_test.go:134](internal/simlease/simlease_test.go:134)).
Do not "fix" that fake to match `simctl boot`. Fix the pool fake to match
the tool the pool calls.

Smallest honest fake:

```go
func (f *fakeExec) SimBoot(udid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs["SimBoot"]; err != nil {
		return err
	}
	state, ok := f.sims[udid]
	if !ok {
		return fmt.Errorf("simctl boot %s: exit status 148", udid)
	}
	if state == "Booted" || state == "Booting" {
		return fmt.Errorf("simctl boot %s: Unable to boot device in current state: %s", udid, state)
	}
	// simctl boot returns when boot has been requested, not when it finished.
	f.sims[udid] = "Booting"
	return nil
}

func (f *fakeExec) SimShutdown(udid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs["SimShutdown"]; err != nil {
		return err
	}
	state, ok := f.sims[udid]
	if !ok {
		return fmt.Errorf("simctl shutdown %s: No device found", udid)
	}
	if state == "Shutdown" {
		return fmt.Errorf("simctl shutdown %s: Unable to shutdown device in current state: Shutdown", udid)
	}
	f.sims[udid] = "Shutdown"
	return nil
}

func (f *fakeExec) SimDelete(udid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs["SimDelete"]; err != nil {
		return err
	}
	state, ok := f.sims[udid]
	if !ok {
		return fmt.Errorf("simctl delete %s: No device found", udid)
	}
	if state == "Booted" || state == "Booting" {
		return fmt.Errorf("simctl delete %s: Unable to delete a device in the current state: %s", udid, state)
	}
	delete(f.sims, udid)
	delete(f.simNames, udid)
	return nil
}
```

A test that can fail: boot, observe `SimList` state `Booting`, call
`SimBoot` again, and require an error. Call `SimDelete` on that UDID and
require an error, and require the UDID to still be listed.

### 3. `simctl list devices` JSON is parsed and never tested. Idle time is then attributed to simctl.

Severity: high. Prune decides which simulators are idle from
`LastUsedAt`. If the parser reads a key simctl does not send, every
simulator looks unused by simctl, and the idle clock falls through to the
data directory's mtime, which moves whenever the simulator writes a log.

[internal/simlease/simctl.go:121](internal/simlease/simctl.go:121)
`ParseDevicesJSON` unmarshals `lastUsedAt`, `dataPath`, `dataPathSize`,
and `deviceTypeIdentifier`. A repo-wide search of `*_test.go` finds no
call to `ParseDevicesJSON`. Inventory then does this
([internal/simlease/inventory.go:165](internal/simlease/inventory.go:165)):

```go
last, src := s.LastUsedAt, "simctl"
// ...
if last.IsZero() && s.DataPath != "" {
    if fi, err := os.Stat(s.DataPath); err == nil {
        last, src = fi.ModTime(), "mtime"
    }
}
```

The tests that expect `LastUsedSource == "simctl"`
([inventory_test.go:155](internal/simlease/inventory_test.go:155)) set
`Sim.LastUsedAt` on the struct. They never pass through the JSON parser,
so a wrong key cannot fail them.

The other parser of the same command,
[internal/simemu/simemu.go:101](internal/simemu/simemu.go:101), does not
read a last-used field at all. Its test
([simemu_test.go:15](internal/simemu/simemu_test.go:15)) builds a
`map[string]any` with `udid`, `name`, `state`, and `isAvailable`,
marshals it, and parses it back. That locks those four keys. It cannot
fail if `deviceTypeIdentifier` is dropped. `SimDevice.DeviceTypeID` is
documented as "populated from simctl list devices --json"
([simemu.go:28](internal/simemu/simemu.go:28)) and is never assigned.
Nothing in the module reads `DeviceTypeID`. The field is dead, and the
test does not say so.

`ParseRuntimeImagesJSON` is tested
([inventory_test.go:387](internal/simlease/inventory_test.go:387)) against
a one-object document the test authored to match the struct tags. That
test fails if `sizeBytes` is renamed in the parser. It does not fail if
`simctl runtime list -j` uses a different document.

This audit did not run simctl. The key simctl has emitted for device
last-boot on current Xcode is `lastBootedAt`, not `lastUsedAt`. Confirm
and capture a fixture (unrun):

```bash
xcrun simctl list devices -j > /tmp/simctl-devices.json
xcrun simctl runtime list -j > /tmp/simctl-runtimes.json
python3 -c 'import json;d=json.load(open("/tmp/simctl-devices.json"));
print(sorted({k for xs in d["devices"].values() for row in xs for k in row}))'
```

Commit those two files under `internal/simlease/testdata/` and parse the
bytes. Do not marshal a Go struct in the test. Smallest test that fails
while the parser reads `lastUsedAt` and the fixture contains only
`lastBootedAt`:

```go
func TestParseDevicesJSON_CapturedSimctl(t *testing.T) {
	data, err := os.ReadFile("testdata/simctl-list-devices.json")
	if err != nil {
		t.Fatal(err)
	}
	sims, err := ParseDevicesJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	var withUse int
	for _, s := range sims {
		if s.UDID == "" || s.State == "" || s.Runtime == "" {
			t.Fatalf("incomplete sim: %+v", s)
		}
		if !s.LastUsedAt.IsZero() {
			withUse++
		}
	}
	if withUse == 0 {
		t.Fatal("no simulator got a last-used time; the JSON key is probably not lastUsedAt")
	}
}
```

Until that fixture exists, point the struct tag at `lastBootedAt` only
after the unrun command shows that key.

### 4. Doctor and the wedge snapshot count devicectl devices the list path has already decided are not USB iOS

Severity: high. `spyder doctor --fix` restarts usbmuxd when it reports a
wedge ([doctor.go:91](doctor.go:91)). A Wi-Fi iPhone or a paired Mac that
devicectl reports `connected` is enough, because those parsers do not
apply the filter the list tests lock in. Restarting usbmuxd drops every
USB phone on the Mac.

Three readers of `xcrun devicectl list devices`:

| Reader | Filter | On command failure |
|---|---|---|
| `parseDevicectlConnectedIOSDevices` [internal/device/ios.go:792](internal/device/ios.go:792) | platform `iOS`, `tunnelState==connected`, `transportType==wired` | error returned |
| `devicectlUDIDs` [internal/wedge/snapshot.go:166](internal/wedge/snapshot.go:166) | `tunnelState==connected` only | error returned, snapshot not parsed |
| `probeDevices` [doctor.go:169](doctor.go:169) | `tunnelState==connected` only. `platform` and `transportType` are decoded and ignored ([doctor.go:186](doctor.go:186)) | `Run`'s error is discarded (`_ = exec.Command(...).Run()`). A non-zero exit that still wrote JSON is treated as a census |

The list test
([internal/device/ios_test.go:91](internal/device/ios_test.go:91)) states
the rule in a fixture: Wi-Fi `localNetwork`, `unavailable`, and a wired
Mac are not connected iOS. `TestParseDevicectlConnectedIOSDevices_WiredOnly`
fails if that function regresses. Nothing feeds that JSON to
`devicectlUDIDs` or `probeDevices`. The wedge tests
([internal/wedge/snapshot_test.go:12](internal/wedge/snapshot_test.go:12))
pass pre-filtered UDID slices to `diffUDIDs` and `buildSnapshot`. A change
to the JSON shape, or counting Wi-Fi as a wedge, cannot fail them.
`doctor_test.go` does not mention devicectl.

Usbmux lists USB devices. A phone that is only on the network is absent
there. Doctor then sets `UsbmuxWedge` ([doctor.go:225](doctor.go:225)) and
`--fix` runs `sudo spyder-killusbmuxd`.

Smallest honest change: one function, used by all three. Put it next to
the list parser and call it from doctor and wedge instead of a second
struct.

```go
// ConnectedWiredIOSUDIDs is the set devicectl reports as a USB iOS device
// with a connected tunnel. Wi-Fi (localNetwork) and Macs are not a usbmux wedge.
func ConnectedWiredIOSUDIDs(data []byte) ([]string, error) {
	set, err := parseDevicectlConnectedIOSDevices(data)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(set))
	for udid := range set {
		out = append(out, udid)
	}
	sort.Strings(out)
	return out, nil
}
```

Add the fixture from `TestParseDevicectlConnectedIOSDevices_WiredOnly` as
a table test that also calls the doctor and wedge decoders (export them,
or move the decode into this function and delete the copies). Require the
only UDID to be `WIRED-IOS`. In `probeDevices`, keep the `Run` error:

```go
if err := exec.Command("xcrun", "devicectl", "list", "devices", "--quiet", "--json-output", path).Run(); err != nil {
    r.DevicectlError = err.Error()
    return r
}
```

### 5. A failed reservation save is still a successful acquire. Two writers share one temp file.

Severity: high. The store is what stops two sessions using one phone. The
tests use an empty path or a writable temp file in one process. They pass
if the write is dropped on the floor, and they never have two stores open
on one file.

[internal/reservations/reservations.go:156](internal/reservations/reservations.go:156),
173, 195, 205, 235, 258, 287, and 318 all do `_ = s.saveLocked()`.
`Acquire` returns the new reservation after a failed save. The caller
holds the phone. The file still shows the previous holder, or no holder.
The next process loads the file and grants the phone again.

[internal/reservations/reservations.go:360](internal/reservations/reservations.go:360)
writes `s.path+".tmp"` and renames it. There is no lock and no generation.
The comment on lines 356–359 says the daemon and `spyder run` may both
write, and that one write is the loser. The loser does not learn it lost.
Both processes return success. The file contains one of the two
reservations.

`simlease` has the same swallow:
[internal/simlease/simlease.go:236](internal/simlease/simlease.go:236)
`mustPersistLocked` logs and continues. `Acquire` still returns the lease
([simlease.go:420](internal/simlease/simlease.go:420)).

`TestPersistence` ([reservations_test.go:207](internal/reservations/reservations_test.go:207))
acquires into a temp dir and reads the file back. It cannot fail for a
discarded error, because the directory is writable. Notify's store does
test a failed save (`TestLegacyStateLoadsAlongsideGenericAndFailedEnqueueRollsBack`
in `internal/notify/events_test.go`). The reservation store does not.

Expiry is also split. `Acquire` and `load` treat `now == ExpiresAt` as
already expired (`Before`). `Authorize`, `Get`, `Release`, and `Renew`
treat that instant as still held (`After`). A restart at that instant
drops a hold that `Authorize` was still enforcing. The tests move the
clock an hour past expiry, so equality never happens.

Smallest honest change in `Acquire` (and the same at every other
`_ = s.saveLocked()`):

```go
if err := s.saveLocked(); err != nil {
    return Reservation{}, fmt.Errorf("save reservations: %w", err)
}
```

And a test:

```go
func TestAcquire_SaveFailureIsNotAHold(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "reservations.json")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s, err := New(path, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire("iPad", "agent", time.Hour, ""); err == nil {
		t.Fatal("acquire succeeded without a durable reservation")
	}
	if _, ok := s.Get("iPad"); ok {
		t.Fatal("in-memory hold survived a failed save")
	}
}
```

For the two-writer race, take an exclusive `flock` on a sibling lock file
for the whole load-modify-save, and reload under that lock. A test opens
two `Store` values on one path, acquires different devices, and requires
both devices to still be present in a third `New` of that path.

### 6. Pool adopt assigns one template to every simulator when the config has more than one

Severity: high. The wrong template means the next release shuts down and
deletes a simulator under another template's linger and GC rules.

[internal/pool/pool.go:390](internal/pool/pool.go:390)
`findTemplateForDevice` does not take the device it is classifying. With
exactly one template for the platform it returns that name for every
device. With two or more, it returns the template of whichever hold the
map yields first, for every device:

```go
for _, h := range holdsByDevice {
    if h.Platform == platform {
        return h.Template
    }
}
```

The call site ([pool.go:256](internal/pool/pool.go:256)) is inside the
loop over simulators and passes the whole hold map. Every iOS template
helper in the tests (`iOSTemplate`, `androidTemplate`) builds a config
with one template, so this branch never runs.

Smallest honest test:

```go
func TestAdopt_TwoTemplatesDoNotShareAHold(t *testing.T) {
	exec := newFakeExec()
	exec.sims["SIM-AAAA"] = "Shutdown"
	exec.simNames["SIM-AAAA"] = "spyder-pool-aaaa"
	exec.sims["SIM-BBBB"] = "Shutdown"
	exec.simNames["SIM-BBBB"] = "spyder-pool-bbbb"
	cfg := &Config{Templates: []TemplateConfig{iOSTemplate("phone"), iOSTemplate("tablet")}}
	// ledger says SIM-AAAA is the phone template; SIM-BBBB is not held
	// ... open a poolstore, insert one hold, Adopt, and require SIM-BBBB
	// to be left unadopted (findTemplateForDevice returns "") and SIM-AAAA
	// to land on "phone", not "tablet".
}
```

The product fix is to look up `holdsByDevice[thisDeviceID]` only, and to
return `""` when more than one template matches and this device has no
hold.

### 7. Hermetic adb tests skip when `adb` is not installed, and device listing has no seam at all

Severity: medium. The command-boundary tests replace `androidAdb` and
never exec `adb`. The skip fires in the environment where a missing
binary would otherwise be the reason to keep the hermetic test. `go test`
then reports PASS.

Skipped only because `exec.LookPath("adb")` failed:

- [internal/device/android_input_test.go:14](internal/device/android_input_test.go:14)
- [internal/device/android_forward_test.go:38](internal/device/android_forward_test.go:38)
- [internal/device/android_fps_test.go:52](internal/device/android_fps_test.go:52) and line 105
- [internal/device/settings_test.go:42](internal/device/settings_test.go:42)

`TestSettingAllowlist_UnknownNeverTouchesShell` in the same file does not
skip, and it uses the same hook. The skip is not required.

`AndroidAdapter.List` and `getprop` do not use the hook. They call
`exec.Command("adb", ...)` ([internal/device/android.go:54](internal/device/android.go:54)
and line 102). There is no test of `adb devices -l` output: the daemon
banner some builds print on stdout (`* daemon not running...`), a serial
in state `unauthorized` or `authorizing`, or `no permissions`. The only
exercise is `TestAndroidList_Live`, which skips unless
`SPYDER_LIVE_ANDROID_SERIAL` is set, and the default gates do not set it
(finding G2). `Output()` also drops stderr, so an adb that prints the
census on stdout and the error on stderr is untested.

`adb track-devices` is in better shape. `readADBEvents`
([internal/notify/device.go:192](internal/notify/device.go:192)) is tested
with length-prefixed snapshots
([internal/notify/events_test.go:221](internal/notify/events_test.go:221)),
including `unauthorized` and `offline`. That test can fail. It does not
cover `authorizing` or `no permissions`.

Smallest change: delete the four `LookPath` skips. Route `List` through
`androidAdb` and add:

```go
func TestList_ParsesAdbDevicesLong(t *testing.T) {
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		if len(args) >= 1 && args[0] == "devices" {
			return []byte("List of devices attached\n" +
				"* daemon not running. starting it now on port 5037 *\n" +
				"USB123\tunauthorized usb:1-1\n" +
				"emulator-5554\tdevice product:sdk model:sdk_gphone64_arm64 device:emu64a\n"), nil, nil
		}
		return []byte("Pixel\n"), nil, nil // getprop
	})
	defer restore()
	list, err := NewAndroidAdapter().List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[1].UUID != "emulator-5554" || list[1].Model == "" {
		t.Fatalf("list = %+v", list)
	}
}
```

The `* daemon` line has two fields, so today's `Fields` split reports a
device whose UUID is `*`. This test fails until that line is ignored.
Confirm against a captured `adb devices -l` (unrun) before treating the
banner line as stdout rather than stderr. If the capture shows it only on
stderr, drop that line from the fixture and keep the `unauthorized` row.

### 8. Silencing a simulator's callservicesd is outside every default gate

Severity: medium. The failure mode is host audio crackle for as long as
the simulator is up (the comment on
[internal/simemu/quiet_audio.go:7](internal/simemu/quiet_audio.go:7)).
`XcrunSimctl.Boot` calls `QuietSimAudio` and ignores the error
([simctl.go:277](internal/simlease/simctl.go:277)). Lease tests substitute
`fakeSimctl`, whose `Boot` does not call it. The only assertion is
`TestBootLeavesCallServicesStopped_Live`, which skips unless
`SPYDER_LIVE_SIM_RUNTIME` is set
([quiet_audio_live_test.go:23](internal/simlease/quiet_audio_live_test.go:23)).
Finding G2 is why that skip is a pass.

`quietSimAudio` is already injected
([quiet_audio.go:33](internal/simemu/quiet_audio.go:33)). A hermetic test
can record the argv. One does not exist. Smallest addition, in `simemu`:

```go
func TestQuietSimAudio_DisablesThenBootsOut(t *testing.T) {
	var got [][]string
	quietSimAudio("UDID", func(args ...string) error {
		got = append(got, append([]string{}, args...))
		return nil
	})
	if len(got) != 2 || got[0][0] != "spawn" || got[0][3] != "disable" {
		t.Fatalf("calls = %#v", got)
	}
	if got[1][3] != "bootout" {
		t.Fatalf("second call = %#v, want bootout", got[1])
	}
}
```

That locks the argv. It does not prove the job stays dead. Keep the live
test, and do not count it as run until a gate invokes it (finding G2).

### 9. `TestNormalizer` discards the acquire that should conflict

Severity: low. The normalizer check that can fail is the `Authorize`
assertion above it. The discarded error is the one that would show a
second owner taking the same key.

[internal/reservations/reservations_test.go:283](internal/reservations/reservations_test.go:283):

```go
_, _ = s.Acquire("00008103-001122334455667A", "tiltbuggy2", 0, "")
```

The comment says this call conflicts because `tiltbuggy` still holds
`iPad`. The error is ignored. The test then releases and acquires again.
If `Acquire` let the second owner through and `Authorize` stayed strict,
this line would not fail.

```go
if _, err := s.Acquire("00008103-001122334455667A", "tiltbuggy2", 0, ""); !IsConflict(err) {
	t.Fatalf("second owner acquired the same device: %v", err)
}
```

---

## Ranked untested paths

Silent failure here is worse than a red unit test, because the default
gates do not exercise the path.

1. **Pool Android boot and shutdown against real `emulator` and `adb`.**
   No test calls `simemu.AVDBoot`. The fake returns a serial the real
   function does not. A leased emulator is not killed, and the next
   acquire starts another. Confirm (unrun), on a disposable AVD, not a
   phone: `go test ./internal/simemu/ -run TestAVDBootReturnsAdbSerial`
   after adding a test that reads `adb devices`. Do not add it to the
   default gate.
2. **Pool `simctl boot` while the device is `Booting`, then delete.**
   Finding 2. A failed shutdown followed by delete removes the book entry
   and leaves the simulator on disk.
3. **`ParseDevicesJSON` on a captured `simctl list devices -j`.**
   Finding 3. Idle prune uses mtime instead of last boot, so a simulator
   that is merely logging looks recently used, or the reverse if mtime is
   stale.
4. **Doctor and wedge devicectl census on a Wi-Fi phone or a paired Mac.**
   Finding 4. `doctor --fix` restarts usbmuxd. The list path's fixture
   already describes the devices that must not count.
5. **Reservation file: failed save, and two processes.**
   Finding 5. Both sessions believe they hold the phone.
6. **Pool adopt with two templates for one platform.**
   Finding 6. GC and linger follow the wrong template.
7. **`AndroidAdapter.List` / `getprop` output, including unauthorized and
   the daemon banner.** Finding 7. A parse bug shows a device named `*`
   or hides an unauthorized phone. State, screenshot, and logcat for
   Android are behind `SPYDER_LIVE_ANDROID_SERIAL` and are not in any
   default suite.
8. **`QuietSimAudio` after `bootstatus`.** Finding 8. Host audio crackle
   for the life of the simulator. The live test is real and skipped.
9. **Leasing a simulator whose simctl state is `Booting` or
   `Shutting Down`.** `Acquire` treats `Booting` as `Booted()` and returns
   `ActionAlreadyRunning` without waiting
   ([simlease.go:347](internal/simlease/simlease.go:347)). `undo` only
   skips shutdown when state is exactly `Shutdown`
   ([simlease.go:613](internal/simlease/simlease.go:613)). `Shutting Down`
   is neither, so release calls `simctl shutdown` and, on the error real
   simctl returns for that state, keeps the lease and sets `LastError`.
   `fakeSimctl` has no `Booting` or `Shutting Down` transition. No test
   sets those states.
10. **Live journeys that do not end in `_Live` and the `agentlive` build
    tag.** Finding G2. Session cancel, agent reconnect, notifications,
    tiltbuggy stream, USB app channel, and the agent journey never run in
    `make test`, `make bullseye`, or a default `make test-report`.
11. **`adb wait-for-device`.** [internal/notify/device.go:33](internal/notify/device.go:33)
    returns nil on exit 0. There is no fake and no test. Some adb builds
    return as soon as the serial exists, including `unauthorized`.
12. **`logcat -t` time format.** [internal/device/android.go:1064](internal/device/android.go:1064)
    passes `since.Format("01-02 15:04:05.000")`. Parser tests use fixture
    lines, not this argv. A device whose logcat rejects that timestamp
    fails only in `TestAndroidLogRange_Live`, which the default gates skip.

---

## Coverage

Read in full, or the whole relevant function where the file is large:

- `Makefile` targets `test`, `bullseye`, `pre-release`, `test-report`,
  `test-integration`, `test-live-*`
- `scripts/test-report.sh`, `scripts/check-test-report-fresh.sh`,
  `scripts/check-test-report-govulncheck-suite.sh`
- `scripts/check-wire-ge.sh` through the ge-absent exit
- `internal/simlease/simctl.go`, `quiet_audio` path via `simemu/quiet_audio.go`,
  `simlease.go` (`New`, persist, `Acquire`, `Release`, `undo`, `Renew`)
- `internal/simlease/simlease_test.go` fake and the tests through
  `TestParseLaunchdSimUptimes`
- `internal/simlease/inventory.go` device last-used section;
  `inventory_test.go` from `TestParseRunningAVDs` to the end, plus the
  ownership assertions around line 155
- `internal/simemu/simemu.go` and `simemu_test.go`
- `internal/pool/executor.go`, `pool.go` adopt through `findTemplateForDevice`
  and boot/shutdown/destroy, `pool_test.go` fake and
  `TestAndroidAcquireReleaseCycle`
- `internal/reservations/reservations.go`, and the persistence and
  normalizer tests
- `internal/device/android.go` `List`, `getprop`, `LogRange`;
  `android_fps.go` hook; the adb skip sites in `android_input_test.go`,
  `android_forward_test.go`, `android_fps_test.go`, `settings_test.go`
- `internal/device/ios.go` devicectl list, connected filter, `runDevicectl*`
- `internal/device/ios_list_test.go` through `TestList_DevicectlFailureKeepsUsbmuxRows`
- `internal/device/ios_test.go` devicectl fixtures and `TestClassifyUSBMuxEntry`
- `internal/wedge/snapshot.go`, `snapshot_test.go`
- `doctor.go` `probeDevices` and the `--fix` path
- `internal/notify/device.go` `WaitDevice`, `watchAndroid`, `readADBEvents`,
  and `TestADBTrackerFramingAndAuthorizedTransitions`

Skimmed, by search rather than a full read: every `t.Skip` and
`//go:build` in `*_test.go`, every `func Test*Live*`, `hygiene.yaml` gate
claims, the testing section of `CLAUDE.md`, and grep hits for `simctl`,
`devicectl`, `adb`, and `saveLocked`.

Did not reach: the bodies of the MCP, app-channel, dashboard, ship,
go-ios, scriptlib, and player C++ tests, beyond the skip and live-name
scan. `player/tools/check-wire-layout.cpp` was not read. Vendored player
trees were not read.
