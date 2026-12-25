# Review mode

A person reviewing a build has a checklist, a device and two hands. Review
mode puts the checklist on the device: the app shows a small pill, reads out
one step at a time, and the reviewer moves on with a tap. Steps that a machine
can do and judge are done first, so the reviewer gets the ones that need a
person. The boxes in the checklist are ticked as steps pass.

The daemon conducts a review. It goes on across restarts of the daemon and of
the app, and an agent can follow it and help.

## Running one

```
spyder review start APP       # open a run; the daemon conducts it from here on
spyder review begin APP       # do the machine's steps when the app connects
spyder review status [APP]    # where each device is, what was found, what is wrong
spyder review read APP        # the whole run as JSON; --run N for an older one
spyder review close APP
spyder review check APP       # read the checklist and its checks, and hold them against the app
spyder review prove APP --device phone=LABPHONE   # does each check catch its fault?
spyder review guide APP       # an MCP server on stdio, for an agent that helps
```

An app has one open run at a time. `start` takes:

- `--begin`: do the machine's steps with no tap, once, when the app connects.
- `--fresh`: clear every box first.
- `--open BUNDLE`: open a build on the review's first device.
- `--quiet`: speak nothing, only show captions.
- `--checklist FILE`: use this checklist and not the configured one.
- `--device NAME=DEVICE`, repeatable: a stand-in. With any given, the run
  reaches the devices named here and no others.
- `--as OWNER`: the reservation to work under.

`status` says when a run is not being conducted, and why: a checklist that
cannot be read, a configuration that does not parse. The daemon tries again
every few seconds, and the run carries on once it can.

## Configuration

`~/.spyder/review/review.json`. Spyder comes with no devices and no apps.

```json
{
  "devices": [
    {"name": "phone",  "spyder": "Phone",  "label": "Phone",  "say": "the phone"},
    {"name": "tablet", "spyder": "Tablet"}
  ],
  "checklists": {"com.example.app": "~/src/app/docs/review-checklist.md"},
  "names": {"com.example.app": "Example"}
}
```

`name` is the word the checklist uses. `spyder` is the device: its inventory
alias, its hardware id, or the name or model of one connected device. `label`
is on the pill and `say` is spoken. The first device is the one a step is done
on when it names none.

A build that the reviewer opens by hand connects by itself, over the tailnet,
from an address and not a device. Say in the inventory which device that is:

```json
{"alias": "Phone", "platform": "android", "android_serial": "...", "attrs": {"tailnet": "phone-node"}}
```

## The checklist

```markdown
# Example: review
## Pass 1: phone <!-- on=phone -->
- [ ] Tap the gear → Settings opens
- [ ] Turn on airplane mode → everything still works <!-- by-hand -->
- [ ] Buy the pack → the locks go <!-- on=tablet -->
```

A step is `- [ ] action → expected`. The conductor adds a short id to each one
(`<!-- r:p9d -->`) and keeps what it knows by that id, so steps can be moved
and reworded. Other words in the comment: `on=` the devices a step is for,
`say="…"` what to read out, `by-hand` for steps done together without the app,
`away` for a step done outside the app, `restart` for one that stops it,
`store` for one done in the build a store serves. On a heading, `on=`,
`by-hand` and `store` hold for every step under it. A word it does not know, an
id used twice or a device it was not told of stops a run from starting, with
the line.

A box is ticked when its step has passed on every device it names. Only the
box changes, and only a box the conductor ticked is unticked. A box ticked by
hand counts as passed.

## The machine's part

`review-checklist.checks.yaml`, beside `review-checklist.md`:

```yaml
app: com.example.app
build: about | .build            # what names the build
restore:                         # done when a pass ends, however it ends
  - call: reset
steps:
  aaa:
    arrange: [{call: reset}]     # sets the scene; not under test
    auto:
      - tap: gear
      - expect: overlays | .top == "settings"
        say: the gear opens Settings
    fault: [{tap: gear}]         # done first, it must make auto fail
  bbb: {needs: [aaa]}            # says again what other steps say
  ccc: {waits: the app cannot be asked this yet}
```

- **Actions**: `call` (a method of the app, `with` parameters), `tap`, `swipe`
  and `drag` a target the app names, `key: back`, `relaunch`, `background`,
  `wait`, `mark`; `repeat` does one several times.
- **Checks** are `WHERE | FILTER`; the filter is jq. `expect` becomes true
  because of the action before it, and proves nothing if it was true already.
  `holds` is only read. `given` must be so for the step to mean anything.
  `$was` is what the same place said when the step began, or at the last
  `mark`. `within` is how long to wait, `say` puts the check in words.
- **Where**: a state slice of the app, `device state|running|posture|ui|alert`,
  `file PATH` in the checklist's repository, or `web https://…` for a public
  page. Nothing on this Mac, its network or the tailnet can be named.

A step that was met is ticked, with the build it was seen on. One that was not
comes first in the reviewer's walk, with what was expected, what was seen and
a picture. Another build opens the machine's steps again; the reviewer's own
stand.

`check` names every misspelt method, slice, path and target. `prove` does each
automatic step as written and then with its fault in place, and names every
step that passes both times. Run it on a lab phone whenever the checks change:
a check that cannot fail is worth nothing.

## Rules it keeps

- **It reaches the review's devices only.** A session on any other device gets
  no call at all, and is named once in the log.
- **The machine's part is silent.** The app is muted before every step. One
  that cannot be muted is not worked. While a pass has a device, nothing else
  can unmute it or speak on it: the sound is locked by the device's hardware
  id, under whatever name it was reached, and in every daemon that shares the
  data directory. A device whose id is not known is given no sound.
- **A personal device is its owner's.** On a device tagged `personal` in the
  inventory, or with `availability: personal-daily`, an armed pass waits until
  the app or the home screen is in front and nobody has touched it for 15
  seconds. It stops as soon as the device is touched, another app comes to the
  front, somebody goes to the home screen or the screen goes off, and when the
  device has not said for 10 seconds. The step it was in is left undone, the
  app is not brought back to the front, and the pill and `status` say why. iOS
  does not say when it is touched, so there a pass begins from a tap on the
  pill. `prove` refuses a personal device.
- **Any other app in front ends the pass**, even one that the pass opened, on
  a personal device. Do such steps by hand, or on a lab device.
- **Only the reviewer passes the reviewer's steps**, on the device. An agent
  can go back, repeat, skip or end.

## An agent that helps

`spyder review guide APP` is an MCP server on stdio for one app's review, for
any MCP client:

```
claude mcp add review -- spyder review guide com.example.app
```

| Tool | |
|---|---|
| `review_read` | the run as it stands; with `wait`, once something changes |
| `review_look` | a screenshot of the app, or one of its state slices |
| `review_move` | back, repeat, skip or end, when the reviewer asks |

The daemon's own verbs do the same from a script or over REST (`review_start`,
`review_begin`, `review_close`, `review_status`, `review_check`,
`review_prove`, `review_read`, `review_watch`, `review_press`, `review_look`).
All of them need the owner's credential. Something that shows reviews
elsewhere calls `review_watch` in a loop: it answers with every open run, and
again whenever one changes. `spyder notify` has `review.started`,
`review.waiting` and `review.completed`.

## What an app offers

Over the app channel (`docs/app-channel-transports.md`):

- a state slice `review`: `{boot, run, pill, tap_count, taps: [{n, button, seq}],
  speech, speech_error, volume_zero}`. `boot` is new for each process, and `n`
  counts taps from its start;
- `review_state {run, pill, active, word}`: show the pill, or with `run: 0`
  take it down;
- `review_step {run, seq, pill, say, caption}`: read a step out, and show it;
- `audio_set_muted {muted}`, for the machine's part.

The pill's buttons are `begin`, `next`, `back`, `repeat`, `skip` and `end`.
