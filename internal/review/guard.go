// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

// guard is the one way from a review to a device, or to its sound. Whatever
// reaches one (the pill, the machine's verbs, status, check, prove) holds a
// guard in place of the link, and a guard carries nothing:
//
//   - to an app session that is not on one of the review's devices,
//   - to a device verb that names anything but such a device (and, for a
//     pass, anything but its own),
//   - that lets a device be heard while a machine pass has its sound: no
//     unmute, and no spoken words.
//
// Which device a session is on is deviceFor's answer and nobody else's, so a
// device the configuration does not address cannot be reached at all.
type guard struct {
	link  Link
	c     *Conductor
	known *reached
	// mine is the device whose sound the holder of this view has taken (a
	// machine pass, or prove); "" for everybody else.
	mine string
}

// reached is which of the sessions seen are on the review's devices.
type reached struct {
	mu       sync.Mutex
	sessions map[string]string // session id -> device, "" for none
	ids      map[string]string // lower-case hardware id -> device
}

var (
	errNotReviewed   = errors.New("that is not one of the review's devices")
	errSoundHeld     = errors.New("a machine pass has the game's sound")
	errSoundUnpinned = errors.New("its sound cannot be pinned to one phone")
)

// guarded is the link as the review may use it.
func (c *Conductor) guarded(link Link) *guard {
	if g, ok := link.(*guard); ok {
		return g
	}
	return &guard{link: link, c: c, known: &reached{sessions: map[string]string{}, ids: map[string]string{}}}
}

// holding is this guard for whoever has taken device's sound.
func (g *guard) holding(device string) *guard {
	h := *g
	h.mine = device
	return &h
}

// device is the review's device a session was last seen on, or "".
func (g *guard) device(session string) string {
	g.known.mu.Lock()
	defer g.known.mu.Unlock()
	return g.known.sessions[session]
}

func (g *guard) Sessions(ctx context.Context, app string) ([]AppSession, error) {
	found, err := g.link.Sessions(ctx, app)
	if err != nil {
		return nil, err
	}
	for _, s := range found {
		device := g.c.deviceFor(ctx, g.link, s)
		g.known.mu.Lock()
		g.known.sessions[s.ID] = device
		if device != "" && s.Phone.ID != "" {
			g.known.ids[strings.ToLower(s.Phone.ID)] = device
		}
		g.known.mu.Unlock()
	}
	return found, nil
}

func (g *guard) Identify(ctx context.Context, name string) (Phone, error) {
	return g.link.Identify(ctx, name)
}

func (g *guard) Personal(p Phone) bool { return g.link.Personal(p) }

func (g *guard) Use(ctx context.Context, p Phone) (Use, error) { return g.link.Use(ctx, p) }

func (g *guard) Ready(ctx context.Context) error { return g.link.Ready(ctx) }

// to is the review's device a session is on, if this guard may reach it.
func (g *guard) to(session string) (string, error) {
	device := g.device(session)
	if device == "" || g.mine != "" && g.mine != device {
		return "", fmt.Errorf("session %s: %w", quoted(session), errNotReviewed)
	}
	return device, nil
}

// named is the review's device a device verb's argument names.
func (g *guard) named(arg string) (string, error) {
	want := strings.ToLower(arg)
	device := ""
	for _, d := range g.c.cfg.Devices {
		if want != "" && strings.ToLower(d.Spyder) == want {
			device = d.Name
			break
		}
	}
	if device == "" {
		g.known.mu.Lock()
		device = g.known.ids[want]
		g.known.mu.Unlock()
	}
	if device == "" || g.mine != "" && g.mine != device {
		return "", fmt.Errorf("device %s: %w", quoted(arg), errNotReviewed)
	}
	return device, nil
}

func (g *guard) State(ctx context.Context, session string) (AppState, error) {
	if _, err := g.to(session); err != nil {
		return AppState{}, err
	}
	return g.link.State(ctx, session)
}

func (g *guard) Call(ctx context.Context, session, method string, params map[string]any) (AppState, error) {
	device, err := g.to(session)
	if err != nil {
		return AppState{}, err
	}
	var st AppState
	err = g.sounding(ctx, device, method, params, func(params map[string]any) error {
		st, err = g.link.Call(ctx, session, method, params)
		return err
	})
	return st, err
}

// on is the review's device a verb's arguments reach. A verb names a session,
// a device, or both, and each must be one this guard may reach: one that names
// neither is not let through, since nothing says whose it would be.
func (g *guard) on(verb string, args map[string]any) (string, error) {
	device := ""
	for _, a := range []struct {
		key string
		is  func(string) (string, error)
	}{{"session_id", g.to}, {"device", g.named}} {
		v, given := args[a.key]
		if !given {
			continue
		}
		name, _ := v.(string)
		if name == "" {
			return "", fmt.Errorf("%s: its %s is not a name: %w", verb, a.key, errNotReviewed)
		}
		d, err := a.is(name)
		if err != nil {
			return "", err
		}
		if device != "" && device != d {
			return "", fmt.Errorf("%s: its session is not on its device: %w", verb, errNotReviewed)
		}
		device = d
	}
	if device == "" {
		return "", fmt.Errorf("%s names no session and no device: %w", verb, errNotReviewed)
	}
	return device, nil
}

func (g *guard) Ask(ctx context.Context, verb string, args map[string]any, wait time.Duration) (any, error) {
	device, err := g.on(verb, args)
	if err != nil {
		return nil, err
	}
	if verb != "app_call" {
		return g.link.Ask(ctx, verb, args, wait)
	}
	// What cannot be read cannot be held to who has the sound.
	method, _ := args["method"].(string)
	params, read := args["params"].(map[string]any)
	if method == "" || !read && args["params"] != nil {
		return nil, fmt.Errorf("app_call: its method and params cannot be read: %w", errNotReviewed)
	}
	var v any
	err = g.sounding(ctx, device, method, params, func(params map[string]any) error {
		sent := maps.Clone(args)
		sent["params"] = params
		var err error
		v, err = g.link.Ask(ctx, verb, sent, wait)
		return err
	})
	return v, err
}

// sounding sends one method call, holding it to who has the device's sound.
// An unmute or words to be spoken go only with the sound taken for as long as
// they are on their way. While a pass has it, an unmute is refused and words
// go as a caption alone. So it is when the sound cannot be pinned to a phone.
func (g *guard) sounding(ctx context.Context, device, method string, params map[string]any, send func(map[string]any) error) error {
	if device == "" {
		return errNotReviewed
	}
	unmute := method == "audio_set_muted" && params["muted"] != true
	say := params["say"]
	speak := method == "review_step" && say != nil && say != ""
	if g.mine == device || !unmute && !speak {
		return send(params)
	}
	release, free, err := g.freeSound(ctx, device)
	// Words that are dropped are not said again, so they wait for a sound
	// that no pass has: another call of this kind is on its way, or a pass
	// has just ended and is letting go. An unmute is tried again by whoever
	// wanted it.
	for until := time.Now().Add(liftWait); speak && err == nil && !free &&
		!g.held(ctx, device) && time.Now().Before(until); {
		if pause(ctx, soundRetry) != nil {
			break
		}
		release, free, err = g.freeSound(ctx, device)
	}
	switch {
	case speak && errors.Is(err, errSoundUnpinned):
		// The pill and the caption still go; nothing is said.
		g.c.logf("review: not spoken: %v", err)
		params = maps.Clone(params)
		params["say"] = ""
	case err != nil:
		return err
	case free:
		defer release()
	case unmute:
		return errSoundHeld
	default:
		params = maps.Clone(params)
		params["say"] = ""
	}
	return send(params)
}

// ── a device's sound ───────────────────────────────────────────────

// soundRetry is how soon words that are waiting for the sound try again.
const soundRetry = 20 * time.Millisecond

// phone is the one phone a device of the review is: what its sound is locked
// under. It is the hardware, never a name, so two callers who mean one phone
// always meet, whether they were given its alias, its serial or its model,
// and a lab phone standing in under the checklist's word for the owner's does
// not hold the owner's. A name that does not mean exactly one phone gets no
// sound: a lock of its own would be a second one on somebody's phone.
func (g *guard) phone(ctx context.Context, device string) (Phone, error) {
	d, ok := g.c.device(device)
	if !ok {
		return Phone{}, fmt.Errorf("%s is not a configured device: %w", quoted(device), errSoundUnpinned)
	}
	p, err := g.link.Identify(ctx, d.Spyder)
	if err != nil {
		return Phone{}, fmt.Errorf("%s: %w: %w", device, errSoundUnpinned, err)
	}
	// A device verb may name it by its id before its app has connected.
	g.known.mu.Lock()
	g.known.ids[strings.ToLower(p.ID)] = device
	g.known.mu.Unlock()
	return p, nil
}

// trySound takes a device's sound if nobody has it. Without facts there is
// nothing to share it through.
func (g *guard) trySound(ctx context.Context, device string) (release func(), ok bool, err error) {
	if g.c.store == nil {
		return func() {}, true, nil
	}
	p, err := g.phone(ctx, device)
	if err != nil {
		return nil, false, err
	}
	return g.c.store.lockSound(p)
}

// freeSound takes a device's sound if nobody has it and no pass is about to:
// what the holder does may be heard.
func (g *guard) freeSound(ctx context.Context, device string) (release func(), ok bool, err error) {
	release, ok, err = g.trySound(ctx, device)
	if err != nil || !ok {
		return nil, false, err
	}
	if g.held(ctx, device) {
		release()
		return nil, false, nil
	}
	return release, true, nil
}

// takeSound waits for a device's sound: for an unmute that is on its way, or
// for whoever else is working the device.
func (g *guard) takeSound(ctx context.Context, device string) (func(), error) {
	for {
		release, ok, err := g.trySound(ctx, device)
		if err != nil || ok {
			return release, err
		}
		if err := pause(ctx, lookEvery); err != nil {
			return nil, err
		}
	}
}

// held says a machine pass has, or is about to have, a device's sound. An
// armed pass on a personal device is not about to: it waits, for as long as
// it takes, until the device is left alone, and until then the game is its
// owner's to hear.
func (g *guard) held(ctx context.Context, device string) bool {
	p, personal := g.personal(ctx, device)
	return !g.elsewhere(ctx, device, p) && g.c.soundHeld(device, !personal)
}

// elsewhere says that the open run has another phone play a device than the
// one, p, this work outside a run has: a pass on that one is no matter here.
// When it cannot be told, it is not so.
func (g *guard) elsewhere(ctx context.Context, device string, p Phone) bool {
	c := g.c
	if c.run == nil || c.run.ID != 0 || c.store == nil || c.opt.Plays == nil || p == (Phone{}) {
		return false
	}
	run, err := c.store.OpenRun(c.run.App)
	if err != nil || run == nil {
		return false
	}
	q, err := g.link.Identify(ctx, c.opt.Plays(run, device))
	return err == nil && q != (Phone{}) && q != p
}

// soundHeld says a machine pass has, or is about to have, a device's sound.
// It is read from the facts, so that `status` and `check` in another process
// know it too. A pass nobody is conducting holds nothing: no one else would
// ever let the game be heard again. When it cannot be told, it is held.
func (c *Conductor) soundHeld(device string, armed bool) bool {
	if c.store == nil || c.run == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.run.ID
	if id == 0 {
		run, err := c.store.OpenRun(c.run.App)
		if err != nil {
			return true
		}
		if run == nil {
			return false
		}
		id = run.ID
	}
	passes, err := c.store.Passes(id)
	if err != nil {
		return true
	}
	switch passes[device].State {
	case PassArmed:
		return armed && c.store.conducted(id)
	case PassRunning, PassRestoring:
		return c.store.conducted(id)
	}
	return false
}
