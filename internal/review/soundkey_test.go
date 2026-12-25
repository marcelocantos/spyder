// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"testing"
)

var ownersPhone = Device{Name: "phone", Spyder: "Phone"}

// caller is one command's own guard: its configuration, what its spyder
// knows, and the facts it shares with every other.
func caller(r *rig, d Device, knows phones) *guard {
	c := &Conductor{cfg: Config{Devices: []Device{d}}, store: r.store, logf: r.logf}
	return c.guarded(&recorder{game: newGame(), knows: knows})
}

// One phone is locked once, whatever name each caller starts from (its alias,
// its serial, its model, the address it dialled in from) and whatever word
// the checklist has for it, in either order.
func TestOnePhoneIsLockedOnceWhateverItIsCalled(t *testing.T) {
	r := newRig(t, roomList)
	ctx := context.Background()
	callers := map[string]Device{
		"by alias":              ownersPhone,
		"by serial":             {Name: "phone", Spyder: "serial-1"},
		"by model":              {Name: "phone", Spyder: "Big Phone 11"},
		"by its address":        {Name: "phone", Spyder: "tailnet:phone-node.t.ts.net"},
		"under another word":    {Name: "tablet", Spyder: "SERIAL-1"},
		"by model, other words": {Name: "tablet", Spyder: "big phone 11"},
	}
	for a, first := range callers {
		for b, second := range callers {
			release, ok, err := caller(r, first, warm).trySound(ctx, first.Name)
			if err != nil || !ok {
				t.Fatalf("%s: not taken: %v %v", a, ok, err)
			}
			if again, ok, err := caller(r, second, warm).trySound(ctx, second.Name); ok || err != nil {
				t.Errorf("%s, then %s: taken twice: %v", a, b, err)
				if ok {
					again()
				}
			}
			release()
		}
	}
}

// A lab phone standing in under the checklist's word for the owner's device
// does not hold the owner's device.
func TestALabStandInDoesNotHoldTheOwnersPhone(t *testing.T) {
	r := newRig(t, roomList)
	ctx := context.Background()
	release, ok, err := caller(r, Device{Name: "phone", Spyder: "labphone"}, warm).trySound(ctx, "phone")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer release()
	owners, ok, err := caller(r, ownersPhone, warm).trySound(ctx, "phone")
	if err != nil || !ok {
		t.Fatalf("the owner's phone is held by a lab proof: %v", err)
	}
	owners()
}

// A name that cannot be matched to one phone takes no sound: no unmute, and
// words go as a caption alone.
func TestANameThatCannotBePinnedIsNotHeard(t *testing.T) {
	r := newRig(t, roomList)
	ctx := context.Background()
	for name, d := range map[string]Device{
		"a name spyder does not know":     {Name: "phone", Spyder: "Phone"},
		"no configured device":            {Name: "other", Spyder: "Phone"},
		"a device with no address at all": {Name: "phone"},
	} {
		g := caller(r, d, phones{})
		if release, ok, err := g.trySound(ctx, "phone"); ok || !errors.Is(err, errSoundUnpinned) {
			t.Errorf("%s: its sound was given: %v %v", name, ok, err)
			if ok {
				release()
			}
		}
		err := g.sounding(ctx, "phone", "audio_set_muted", map[string]any{"muted": false}, func(map[string]any) error {
			t.Errorf("%s: an unmute went out", name)
			return nil
		})
		if !errors.Is(err, errSoundUnpinned) {
			t.Errorf("%s: unmute: %v", name, err)
		}
		said, caption := "not sent", ""
		if err := g.sounding(ctx, "phone", "review_step", map[string]any{"say": "hello", "caption": "hello"}, func(p map[string]any) error {
			said, caption = p["say"].(string), p["caption"].(string)
			return nil
		}); err != nil || said != "" || caption != "hello" {
			t.Errorf("%s: words: said %q, caption %q, %v", name, said, caption, err)
		}
	}
}

// While a proof has a phone, `review status`, which knows the phone only as
// the game that dialled in, cannot unmute it.
func TestStatusCannotUnmuteAPhoneUnderProof(t *testing.T) {
	r := newRoom(t, roomChecks)
	ctx := context.Background()
	lab := r.cfg
	lab.Devices = []Device{{Name: "phone", Spyder: "Big Phone 11"}} // the proof was given its model
	var tried []error
	dialled := &fakeLink{session: "d", device: "tailnet:phone-node.t.ts.net", dialIn: true, phones: warm}
	r.g.muting = func() {
		if tried != nil {
			return
		}
		// Another command, and the game's own lock is held by this hook:
		// only the other link is called.
		c := &Conductor{cfg: Config{Devices: []Device{ownersPhone}}, store: r.store, run: &Run{App: "com.example.game", ID: 99}, logf: r.logf}
		g := c.guarded(dialled)
		found, err := g.Sessions(ctx, "com.example.game")
		if err != nil {
			t.Error(err)
			return
		}
		tried = append(tried, unmute(ctx, g, found[0]))
	}
	err := Prove(ctx, r.g, lab, Options{Facts: r.store}, "com.example.game", nil, func(string, ...any) {})
	if len(tried) != 1 {
		t.Fatalf("the proof never muted (%v)", err)
	}
	if !errors.Is(tried[0], errSoundHeld) || len(dialled.calls) != 0 {
		t.Errorf("unmuted during a proof: %v, sent %v", tried[0], dialled.calls)
	}
}

// An armed or running pass on the owner's phone is no matter to a proof on a
// lab phone under the same word; with the same phone, or one that cannot be
// told apart, the proof keeps away.
func TestAPassOnTheOwnersPhoneDoesNotStopALabProof(t *testing.T) {
	r := newRoom(t, roomChecks)
	release, err := r.store.lockRun(r.c.run.ID, theApp)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := r.store.SetPass(r.c.run.ID, "phone", PassFact{State: PassRunning}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for plays, free := range map[string]bool{"Phone": true, "labphone": false, "nobody": false} {
		g := caller(r.rig, Device{Name: "phone", Spyder: "LabPhone"}, warm)
		g.c.run = &Run{App: theApp}
		g.c.opt.Plays = func(*Run, string) string { return plays }
		if g.held(ctx, "phone") == free {
			t.Errorf("the open run's phone is %s: held %v", plays, !free)
		}
	}
}
