// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const theApp = "com.example.game"

// alone is a personal phone that nobody is touching, with the app in front.
func alone() Use {
	return Use{Awake: true, CanSay: true, AppKnown: true, App: theApp, Touched: time.Now().Add(-time.Hour)}
}

// ownRoom is a room on somebody's own phone, its first step under way for as
// long as a test needs it to be.
func ownRoom(t *testing.T) *room {
	t.Helper()
	r := quickRoom(t, slowDoor)
	r.g.personal, r.g.use, r.g.stuck["open"] = true, alone(), true
	return r
}

// The pass gives a personal phone up as soon as its owner shows, records
// nothing of the step it was in, says why, and does not take the screen back.
func TestAPassGivesAPersonalPhoneUpWhenItsOwnerWantsIt(t *testing.T) {
	for name, c := range map[string]struct {
		shows func(u *Use)
		why   string
	}{
		"touched":        {func(u *Use) { u.Touched = time.Now().Add(time.Hour) }, "it was touched"},
		"another app":    {func(u *Use) { u.App = "com.example.mail" }, "com.example.mail is in front"},
		"home":           {func(u *Use) { u.App, u.Home, u.AppKnown = "", true, true }, "it is at its home screen"},
		"screen off":     {func(u *Use) { u.Awake = false }, "its screen is off or locked"},
		"locked, no say": {func(u *Use) { *u = Use{} }, "its screen is off or locked"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := ownRoom(t)
			r.g.taps = 0
			r.c.Arm()
			r.conduct()
			r.g.until(t, "the first step", r.said("Checking 1/3"))
			launched := 0
			r.g.do(func() { launched = r.g.launched; c.shows(&r.g.use) })
			// Home is the pass's own doing for a moment after it began.
			r.g.until(t, "the pass ends", r.logged("The machine pass ended early: you are using this device ("+c.why+")"))
			r.halt()
			if r.g.launched != launched {
				t.Errorf("the app was brought to the front %d times after its owner took the phone", r.g.launched-launched)
			}
			if r.boxOf("door") != "[ ]" || len(r.c.seen["door"]["phone"]) != 0 {
				t.Error("the step that was cut off has a result")
			}
			if n := len(r.g.calls); r.g.calls[n-2] != "reset" || r.g.muted {
				t.Errorf("the app was not put back: %v, muted %v", r.g.calls, r.g.muted)
			}
			for _, s := range r.g.shown {
				if strings.Contains(s, "ended early") {
					t.Errorf("the report was spoken to somebody who is using the phone: %q", s)
				}
			}
		})
	}
}

// While its owner is in another app the game is not put back, nor called up:
// it is put back when it is next in front.
func TestAnAppBehindTheOwnersIsPutBackWhenItIsNextThere(t *testing.T) {
	r := ownRoom(t)
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the first step", r.said("Checking 1/3"))
	launched := 0
	r.g.do(func() { launched, r.g.asleep = r.g.launched, true; r.g.use.App = "com.example.mail" })
	r.g.until(t, "the pass is over", r.logged("the machine pass took"))
	time.Sleep(3 * pollEvery) // several chances to call the app up
	r.g.do(func() {
		if r.g.launched != launched {
			t.Error("the game was put over the app its owner is in")
		}
		r.g.asleep = false
		r.g.use = alone()
	})
	r.g.until(t, "it is put back", r.logged("you are using this device (com.example.mail is in front)"))
	r.g.until(t, "it is heard again", func() bool { return !r.g.muted })
}

// An armed pass begins on a personal phone only when it has been left alone,
// and until then its owner can hear the game.
func TestAnArmedPassWaitsForAPersonalPhoneToBeLeftAlone(t *testing.T) {
	for name, set := range map[string]func(g *game){
		"just used":     func(g *game) { g.use.Touched = time.Now().Add(time.Hour) },
		"in mail":       func(g *game) { g.use.App = "com.example.mail" },
		"screen off":    func(g *game) { g.use.Awake = false },
		"does not say":  func(g *game) { g.use = Use{Awake: true} },
		"cannot answer": func(g *game) { g.useErr = errors.New("adb: device offline") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := ownRoom(t)
			set(r.g)
			r.c.Arm()
			r.conduct()
			r.g.until(t, "it waits", r.logged("the machine pass waits: "))
			if s := r.c.Status(); !strings.Contains(s, "(waits: ") {
				t.Errorf("status does not say so:\n%s", s)
			}
			ctx := context.Background()
			g := r.c.guarded(r.g)
			found, err := g.Sessions(ctx, theApp)
			if err != nil {
				t.Fatal(err)
			}
			if err := unmute(ctx, g, found[0]); err != nil {
				t.Errorf("the game is kept from its owner while the pass waits: %v", err)
			}
			r.g.do(func() {
				if r.g.launched != 0 {
					t.Error("the app was brought to the front")
				}
			})
			if name == "just used" {
				r.g.do(func() { r.g.use = alone() })
				r.g.until(t, "it begins", r.said("Checking 1/3"))
			}
		})
	}
}

// What the pass does to the device is not its owner's doing.
func TestThePassDoesNotMistakeItselfForItsOwner(t *testing.T) {
	g := newGame()
	g.use = alone()
	w := newWatch(g, g, ownPhone, theApp, time.Now().Add(-time.Minute))
	ctx := context.Background()
	acts := func(verb string, after func(u *Use)) {
		t.Helper()
		if _, err := w.Ask(ctx, verb, map[string]any{}, time.Second); err != nil && errors.As(err, new(inUse)) {
			t.Fatalf("%s: %v", verb, err)
		}
		after(&g.use)
		if err := w.check(ctx); err != nil {
			t.Fatalf("after its own %s: %v", verb, err)
		}
	}
	acts("input_key", func(u *Use) { u.Touched, u.App, u.Home = time.Now(), "", true })
	acts("launch_app", func(u *Use) { u.Touched = time.Now() }) // still at home for a moment
	g.use = alone()
	acts("terminate_app", func(u *Use) { u.App, u.Home = "", true })
	acts("launch_app", func(u *Use) { *u = alone() })
	// Its own key does not excuse another app.
	acts("input_key", func(*Use) {})
	g.use.App, g.use.Home = "com.example.phonecall", false
	if err := w.check(ctx); !errors.As(err, new(inUse)) {
		t.Fatalf("a call that came to the front: %v", err)
	}
	// Once somebody is there nothing more is done to the device.
	was := g.launched
	for _, verb := range []string{"launch_app", "input_key", "terminate_app", "app_input"} {
		if _, err := w.Ask(ctx, verb, map[string]any{}, time.Second); !errors.As(err, new(inUse)) {
			t.Errorf("%s after that: %v", verb, err)
		}
	}
	if g.launched != was {
		t.Error("the app was brought to the front")
	}
}

// A device that stops saying whether it is in use is not driven on for long.
func TestAPassDoesNotDriveAPersonalPhoneBlind(t *testing.T) {
	g := newGame()
	g.use = alone()
	w := newWatch(g, g, ownPhone, theApp, time.Now())
	g.useErr = errors.New("adb: device offline")
	if err := w.check(context.Background()); err != nil {
		t.Fatalf("one look that failed ended it: %v", err)
	}
	w.sawLast = time.Now().Add(-blindFor - time.Second)
	if err := w.check(context.Background()); !errors.As(err, new(inUse)) {
		t.Fatalf("still driving: %v", err)
	}
}

// Prove breaks the app on purpose. That is for a lab phone.
func TestProveRefusesAPersonalPhone(t *testing.T) {
	r := quickRoom(t, roomChecks)
	r.g.personal = true
	err := Prove(context.Background(), r.g, r.cfg, Options{Facts: r.store}, theApp, nil, func(string, ...any) {})
	if err == nil || !strings.Contains(err.Error(), "somebody's own device") {
		t.Errorf("%v", err)
	}
	if len(r.g.calls) != 0 || r.g.launched != 0 {
		t.Errorf("the phone was worked: %v", r.g.calls)
	}
}

// A run started with an app to open opens it on a lab phone whatever name
// the phone was given, and on somebody's own only when it lies unused at its
// home screen and says so.
func TestAnAppIsOpenedOnlyOnAPhoneNobodyIsUsing(t *testing.T) {
	r := newRig(t, roomList)
	home := Use{Awake: true, CanSay: true, AppKnown: true, Home: true, Touched: time.Now().Add(-time.Hour)}
	unsaid, touched, away := home, home, home
	unsaid.Touched, touched.Touched, away.Home = time.Time{}, time.Now(), false
	for what, c := range map[string]struct {
		personal, opens bool
		use             Use
	}{
		"a lab phone": {false, true, Use{}}, "lying unused": {true, true, home},
		"not saying when it was touched": {true, false, unsaid}, "just touched": {true, false, touched}, "in another app": {true, false, away},
	} {
		d := Device{Name: "phone", Spyder: "big phone 11"}
		g := caller(r, d, warm)
		l := g.link.(*recorder)
		l.game.personal, l.game.use = c.personal, c.use
		g.c.opt.Open = theApp
		if err := g.c.openOn(context.Background(), g, d); (err == nil) != c.opens {
			t.Errorf("%s: %v", what, err)
		}
	}
}
