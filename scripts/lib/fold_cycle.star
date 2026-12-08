# Fold and unfold a foldable with an app running, screenshot each posture,
# and check the app survived (🎯T296).
# Params: device; path (an app to deploy) or bundle_id (an installed app);
#         postures? (default ["unfolded", "folded", "unfolded"]);
#         settle_ms? (pause after each posture change, default 1500);
#         owner? (reservation owner, needed when the device is reserved).
#
# Needs a device whose posture spyder can set: a foldable Android emulator
# (emu_create with device_profile pixel_fold, pixel_9_pro_fold or
# pixel_10_pro_fold). A physical foldable or the iPhone Duo simulator fails
# at the first posture change with the reason.
#
# The app passes when it is running after every posture change. Its pid is
# recorded each time: the same pid means it handled the change in place, a
# new pid means it was restarted (reported as recreated, not a failure).
# An app that is gone after a change fails the run.
#
#   run_script(path="fold_cycle",
#              params={"device": "emulator-5554", "path": "/path/to/app.apk"})

device = params["device"] if "device" in params else ""
path = params["path"] if "path" in params else ""
bundle = params["bundle_id"] if "bundle_id" in params else ""
postures = params["postures"] if "postures" in params else ["unfolded", "folded", "unfolded"]
settle_ms = int(params["settle_ms"]) if "settle_ms" in params else 1500
owner = params["owner"] if "owner" in params else ""

if not device or not (path or bundle):
    fail("fold_cycle: params device and path (or bundle_id) are required")

if path:
    if bundle:
        d = deploy_app(device=device, path=path, bundle_id=bundle, owner=owner)
    else:
        d = deploy_app(device=device, path=path, owner=owner)
    bundle = d["bundle_id"]
else:
    launch_app(device=device, bundle_id=bundle, owner=owner)

def running_pid():
    r = is_running(device=device, bundle_id=bundle)
    if r["state"] != "running":
        return 0
    return r["pid"] if "pid" in r else -1

sleep(settle_ms)
first_pid = running_pid()
if first_pid == 0:
    fail("fold_cycle: %s is not running on %s after launch" % (bundle, device))

steps = []
pid = first_pid
recreated = 0
for want in postures:
    p = posture(device=device, state=want, owner=owner)
    sleep(settle_ms)
    shot = screenshot(device=device, owner=owner)
    now = running_pid()
    step = {
        "posture": p["posture"],
        "device_state": p["device_state"] if "device_state" in p else "",
        "width": p["width"] if "width" in p else 0,
        "height": p["height"] if "height" in p else 0,
        "screenshot": shot["path"],
        "display": shot["display"] if "display" in shot else "",
        "pid": now,
    }
    steps.append(step)
    if now == 0:
        fail("fold_cycle: %s died after the change to %s on %s (screenshot %s)" % (bundle, want, device, shot["path"]))
    if now != pid:
        recreated += 1
    pid = now

emit({
    "recipe": "fold_cycle",
    "device": device,
    "bundle_id": bundle,
    "first_pid": first_pid,
    "recreated": recreated,
    "steps": steps,
})
