// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// A machine pass may work a device somebody uses as their own, and gives it
// up the moment they want it. This file says when that is. It applies to a
// personal device alone (Link.Personal): on a lab device other programs'
// input is no person's.
//
// Three things say a person is there: input the pass did not cause, an app
// in front that is not the one under review, and a screen that went off or
// was locked. What the pass does to the app goes over the app channel, which
// the device does not count as input. What it does to the device (start the
// app, stop it, press a key) can look like a person, so the time it takes is
// set aside; so is the home screen after the pass itself left the app.
//
// Another app in front always ends the pass, even one that a step of the
// pass opened: a call that rings looks the same, and the pass would put the
// game over it.

const (
	// useEvery is how often a device is looked at during a pass.
	useEvery = time.Second
	// beginGrace is how long after a pass begins the device's input is still
	// the tap that began it.
	beginGrace = 1500 * time.Millisecond
	// ownSlack is how far the time a device gives for its last input may be
	// off from when the pass caused it.
	ownSlack = 1500 * time.Millisecond
	// frontWait is how long the home screen may show after the app was asked
	// to come back.
	frontWait = 5 * time.Second
	// blindFor is how long a pass goes on while the device does not say
	// whether it is in use.
	blindFor = 10 * time.Second
	// leftAlone is how long a personal device must have had no input before
	// an armed pass begins on it by itself.
	leftAlone = 15 * time.Second
	// recentUse is how lately a device was touched for it to be in use, when
	// a pass from before this conductor is to be put back.
	recentUse = time.Minute
)

// whyInUse opens the reason of a pass that ended because the device was
// wanted.
const whyInUse = "you are using this device"

// inUse says a person is at the device, and how that shows.
type inUse struct{ sign string }

func (e inUse) Error() string { return whyInUse + " (" + e.sign + ")" }

// driving are the verbs that act on the device itself, and may look like a
// person to it.
var driving = map[string]bool{"launch_app": true, "terminate_app": true, "input_key": true}

// watch looks at a personal device while a pass has it. It stands between the
// pass and the device's verbs.
type watch struct {
	Verbs
	look   func(ctx context.Context) (Use, error)
	bundle string
	// stop ends the pass.
	stop context.CancelCauseFunc

	mu sync.Mutex
	// since is when input began to count.
	since time.Time
	own   []span
	// left says the pass itself took the app out of the front; homeUntil is
	// when the home screen stops being its doing.
	left      bool
	homeUntil time.Time
	sawLast   time.Time // the last time the device answered
	found     error     // the first sign of a person
}

type span struct{ from, to time.Time }

func newWatch(link Link, verbs Verbs, p Phone, bundle string, since time.Time) *watch {
	return &watch{Verbs: verbs, bundle: bundle, since: since, sawLast: time.Now(),
		// A pass may begin from the home screen, and brings the app up itself.
		homeUntil: time.Now().Add(beginGrace + frontWait), stop: func(error) {},
		look: func(ctx context.Context) (Use, error) { return link.Use(ctx, p) }}
}

// sign is what of a look says that a person is there; empty for nothing.
func (w *watch) sign(u Use, now time.Time) string {
	if !u.Awake {
		return "its screen is off or locked"
	}
	if !u.CanSay {
		return ""
	}
	if u.AppKnown {
		switch {
		case u.Home && !w.left && now.After(w.homeUntil):
			return "it is at its home screen"
		case !u.Home && u.App != w.bundle:
			return plainName(u.App) + " is in front"
		}
	}
	if u.Touched.After(w.since) {
		for _, s := range w.own {
			if u.Touched.After(s.from.Add(-ownSlack)) && (s.to.IsZero() || u.Touched.Before(s.to.Add(ownSlack))) {
				return ""
			}
		}
		return "it was touched"
	}
	return ""
}

// plainName is a package's name as it can be shown and spoken.
func plainName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '.' || r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return -1
	}, s)
}

// check looks once, and ends the pass if somebody is there.
func (w *watch) check(ctx context.Context) error {
	w.mu.Lock()
	found := w.found
	w.mu.Unlock()
	if found != nil {
		return found
	}
	u, err := w.look(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	sign := ""
	switch {
	case err == nil:
		w.sawLast = now
		sign = w.sign(u, now)
	case now.Sub(w.sawLast) > blindFor:
		sign = "or may be: it does not say"
	}
	if sign != "" && w.found == nil {
		w.found = inUse{sign}
		w.stop(w.found)
	}
	if w.found == nil {
		return nil
	}
	return w.found
}

// run looks until ctx ends or somebody is there.
func (w *watch) run(ctx context.Context) {
	for w.check(ctx) == nil && pause(ctx, useEvery) == nil {
	}
}

// Ask lets a verb through. Nothing touches the device after a person was
// seen, and a verb that would take the screen from them looks first.
func (w *watch) Ask(ctx context.Context, verb string, args map[string]any, wait time.Duration) (any, error) {
	if !driving[verb] {
		w.mu.Lock()
		found := w.found
		w.mu.Unlock()
		if verb == "app_input" && found != nil {
			return nil, found
		}
		return w.Verbs.Ask(ctx, verb, args, wait)
	}
	if err := w.check(ctx); err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.own = append(w.own, span{from: time.Now()})
	n := len(w.own) - 1
	if verb != "launch_app" {
		w.left = true
	}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.own[n].to = time.Now()
		if verb == "launch_app" {
			w.left, w.homeUntil = false, time.Now().Add(frontWait)
		}
	}()
	return w.Verbs.Ask(ctx, verb, args, wait)
}

// present says whether the app is there and answers, without bringing it to
// the front: that would take the screen from whoever is in another app.
func (m *machine) present(ctx context.Context) error {
	_, err := m.app(ctx, "app_state", map[string]any{"slice": "review"}, readWait)
	return err
}

// whyCut is why a pass whose context ended was ended.
func whyCut(ctx context.Context) string {
	var used inUse
	if errors.As(context.Cause(ctx), &used) {
		return used.Error()
	}
	return whyStopped
}

// personal is the phone a session is on when somebody uses it as their own.
func (g *guard) personal(ctx context.Context, device string) (Phone, bool) {
	p, err := g.phone(ctx, device)
	return p, err == nil && g.Personal(p)
}

// mayBegin says whether an armed pass may begin on a device now. On a
// personal one it waits until the device has been left alone: whoever armed
// it is not known to be the person holding it.
func (c *Conductor) mayBegin(ctx context.Context, g *guard, s AppSession, device string) bool {
	c.mu.Lock()
	armed := c.passes[device].State == PassArmed
	place, _, _ := c.store.PlaceOf(c.run.ID, device)
	c.mu.Unlock()
	if !armed {
		return true
	}
	p, personal := g.personal(ctx, device)
	if !personal {
		return true
	}
	u, err := g.Use(ctx, p)
	why := ""
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		why = "spyder cannot tell whether the device is in use. Tap the pill to begin"
	case !u.CanSay:
		why = "this device does not say when it is in use. Tap the pill to begin"
	case place.Walking:
		why = "a walk is under way on the device"
	case !u.Awake:
		why = "the device's screen is off or locked"
	case !u.AppKnown || !u.Home && u.App != s.Bundle:
		why = "the app is not in front"
	case u.Touched.IsZero() || time.Since(u.Touched) < leftAlone:
		why = fmt.Sprintf("the device was used just now; it begins when it has been left alone for %d seconds", int(leftAlone/time.Second))
	}
	c.wait(device, why)
	return why == ""
}

// wait records why an armed pass has not begun, for status and the feed.
func (c *Conductor) wait(device, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waits == nil {
		c.waits = map[string]string{}
	}
	if c.waits[device] == why {
		return
	}
	c.waits[device] = why
	if why != "" {
		c.logf("review: %s: the machine pass waits: %s", device, why)
	}
	c.store.touched()
}
