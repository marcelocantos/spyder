# iOS automation recovery (🎯T339)

A successful install does not tell a harness whether it can drive the UI.
Read [the runner contract](resident-game-input-agent.md) and check
`agent_status`. If a live approval is pending, approve it at the device.
After an approval attempt ends, hold the unlocked device and run
`spyder agent retry <device>`. The prompt is sent by that command; tap
Allow within 60 seconds. A reservation holder can still pass
`agent_ensure(device, owner, retry=true)`. Check for a fresh ready reply
before driving the UI. A daemon restart restores the recorded consent
failure and the attempt count. It does not launch another prompt, and it
cannot grant consent.

## What happened

In the seven days ending 19 December 2026 at 18:54 AEDT, the release
daemon logged 49 DeviceKit starts, 12 adoptions of answering runners
and 44 exits. An exit may be a failed startup or a retry. Spyder does
not record every transition to ready, so these logs cannot give an
outage count or uptime percentage.

| Device | Starts | Lost testmanagerd | Adopted host exited | XCTest approval timeout | Spyder window expired | USB budget resets |
|---|---:|---:|---:|---:|---:|---:|
| Lab iPhone 13 | 17 | 8 | 2 | 5 | 0 | 7 |
| Lab iPad mini | 12 | 3 | 1 | 7 | 0 | 5 |
| Personal iPad Air | 20 | 11 | 3 | 3 | 1 | 12 |

Count one `resident agent launch exited` line per exit in the LaunchAgent
log and its two rotations, using the top-level reason. Embedded runner
output repeats errors. Fourteen of the 28 connection or adopted-host exits
had a matching device detach within one second. A detach is the host's
observation and does not establish whether anyone pulled a cable.
Nine more exits coincided with development daemons taking or stopping
the shared tunnel. The cause of the remaining five is unknown.
All 15 XCTest timeouts came 60–63 seconds after launch, well before
Spyder's ten-minute limit.
The 479 `agent tick` warnings include 242 foreign-host refusals, 119
PasswordProtected responses, 113 process lookup deadlines, three RSD
timeouts and two missing-device errors. Repeated polls are not separate
incidents.

## Incident chronology

Times are local. A launch below means an attempt. Adoption confirms a
runner answered. Where no later confirmation exists, recovery is unknown.

| December | Evidence and next observation |
|---|---|
| 12–13 | Air detached at 21:44. Reconnected at 08:16, launched 08:17 and adopted 13:48. |
| 13 | All three lost their hosts at 14:59 when cv 2722 stopped adopted tunnel 40274. The phone and Air restarted at 14:59 and 15:00 and lost testmanagerd again at 15:38 when cv 2737 stopped its tunnel. The phone relaunched at 15:43 and 18:00 around another loss at 17:55 (cv 2758). Its 18:27 exit coincided with cv 2845 stopping its tunnel and the release daemon shutting down. Between 14:59 and 18:27 the release daemon logged 1,250 registry bind failures. One 18:29 phone launch failed after two seconds for unknown reasons, followed by another at 18:29:47. The mini launched at 18:29. The Air timed out at 18:28. |
| 13 | All three detached at 19:17. Phone and mini exited. All three received new budgets but timed out by 19:20. At the 20:24 restart the mini timed out again, the phone relaunched and the Air reached Spyder's ten-minute limit at 20:35. Mini and Air relaunched after reconnects at 20:26 and 22:02. All three were adopted at 23:34. |
| 14 | Air detached at 11:22 and 16:35, relaunched 11:23 and 17:04. Both lab hosts exited at 17:03 alongside another 217 registry bind failures. The mini timed out at 17:04 and 17:41, then launched at 21:06. The phone relaunched at 17:04 and was adopted at 17:39. Air and phone detached at 17:16 and 19:00. A second daemon owned their replacements until adoption at 19:19 (🎯T335). After the 21:04 upgrade the Air launched at 21:05 and the phone timed out, then relaunched on reconnect at 21:55. |
| 15 | Phone detached 08:23, returned 08:32 and timed out 08:33. All detached 14:16, losing the two iPad hosts. Reconnect at 19:28 and daemon restart at 19:37 led to a phone launch and two iPad timeouts. |
| 16 | Phone detached 13:02, relaunched 13:09 and timed out 13:10. Air returned at 19:52, detached 19:55 and again 21:48 after its 21:47 return. Relaunched 21:49. |
| 17–18 | Air lost testmanagerd at 11:25 without a logged detach. Three pending replacements lost it at 11:30, 11:36 and 11:41. No further launch until 18 December. Phone and mini reconnected at 18:11 on 17 December. The phone launched, the mini timed out. Both iPads launched after 20:09 reconnects on 18 December. |
| 19 | Mac booted at 10:41:59. Spyder started at 10:52:11 and replaced its starting tunnel immediately (🎯T337). The stale phone runner was terminated at 10:52:40. Phone and mini launches lasted 61 seconds each. XCTest ended them at 10:53:47 and 10:54:40. Both remained consent_required with one attempt hours later. PasswordProtected occurred later, 13:49–14:21. The Air launched at 10:54, detached 12:01 and relaunched after USB returned at 18:52. |

The development daemon in cv 2644 adopted tunnel 88828 at 17:03:34 on
14 December. Both lab hosts exited within two seconds. Version 0.132.0
introduced single ownership that evening (🎯T334). The two storms of
registry bind failures predate that change.

## Reservation and deployment evidence

The daemon recorded 23 iPhone, eight mini and 36 Air reservations.
No lab phone or mini acquisition appears after 14 December. These are
release-daemon leases. A cv lab pool slot is a separate resource.

On 19 December the Air was absent from Spyder's USB list during six
direct CoreDevice job failures. Jobs 6195, 6205 and 6232 installed the
app but SpringBoard denied launch while locked. Job 6203 timed out
retrieving developer image metadata, 6204 reported unreachable and
6233 reported XPC remoteService unavailable. The install in 6205 proves
installation recovered, but launch still failed. The USB return at
18:52 proves neither launch nor UI readiness. Job 3817 on 14 December
failed to install the app's embedded profile on the phone. None of
these failures establishes a DeviceKit signing failure.

## Proposed supervision changes

Keep the existing supervisor and its ownership and retry limits. Each
device needs a record of the last observation, last verified reply,
current blocker, time it began and recovery action. Publish transitions
to the operator and reservation holder once per change. Keep an expired
approval distinct from a live prompt. Clear the incident only on a fresh
DeviceKit reply. A failed probe must invalidate stale readiness without
killing a runner merely because the probe failed.

Use one in-flight pass per device so a slow launch cannot delay the rest
of the fleet. Serialize initialisation on that device and preserve the
single tunnel owner. Wait for the registry on startup (🎯T337). Retry
transient transport faults within the existing budget. Wait for unlock
on a lock refusal. Never renew a consent budget on a timer. An unattended
retry can launch another prompt while nobody is there to approve it.

Allow one to two engineering days for the state, notification and
concurrency work plus an attended lab slot. First drive the failure
transitions with deterministic probes. Then reserve a lab device, exercise
the real missed-prompt and reconnect path and verify one blocker, one
recovery and a fresh USB RPC reply. Check the sibling device remains
responsive. The missed prompt alone costs about a minute because XCTest
must expire it. A human must be there for the physical reconnect and
approval.

The machine parts of this section (per-device health, probe failure
without killing a live runner, one in-flight pass per device, the tunnel
startup wait, and one notice per change) are in the code on
`ios-automation-health`. A notice is `jevons notify raise` with the
instruction in `--body` and severity `warning` (readiness is `info`).
A missing or refusing `jevons` is logged and does not stop supervision;
the same text falls back to a macOS banner. The attended run on a
reserved lab device is still the owner's.
