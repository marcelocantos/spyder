// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
)

// How often the conductor looks: at each attached app for taps, and at
// spyder for apps that came or went.
const (
	pollEvery     = 200 * time.Millisecond
	sessionsEvery = time.Second
	// An app that answers nothing for this long is away (in the background,
	// or behind system Settings); when it answers again the step is said
	// once more, in short form.
	awayAfter = 3 * time.Second
	// How often spyder's mute is lifted again on an app that dialled in, and
	// how long one try may take: an app in the background answers nothing.
	liftEvery = 2 * time.Second
	liftWait  = 2 * time.Second
)

// Conduct attends every device of the run until ctx ends: it shows each app
// its pill, acts on the pill's buttons, and keeps the checklist's ticks in
// step with the facts. A run has one conductor at a time: a second Conduct of
// the same open run, in this process or another, is refused.
func (c *Conductor) Conduct(ctx context.Context, link Link) error {
	// Resume has taken the lock already; a conductor that Start made takes
	// it here. Either way it is let go when Conduct returns.
	release := c.release
	c.release = nil
	if release == nil {
		var err error
		if release, err = c.store.lockRun(c.run.ID, c.run.App); err != nil {
			return err
		}
	}
	defer release()
	ctx, crash := context.WithCancelCause(ctx)
	defer crash(nil)
	c.crash = crash
	type attended struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	live := map[string]attended{}
	// Everything from here on goes to the devices through the guard.
	g := c.guarded(link)
	link = g
	// at is the session each device's app is on, for the machine pass.
	at := map[string]AppSession{}
	workers := passWorkers{busy: map[string]bool{}}
	defer func() {
		// A fault in this goroutine ends the workers too: nobody else would.
		crash(nil)
		workers.wg.Wait()
	}()
	c.adoptPasses()
	// Sessions that are not the review's to touch, said once.
	left := map[string]bool{}
	var wg sync.WaitGroup
	defer func() {
		for _, a := range live {
			a.cancel()
		}
		wg.Wait()
	}()
	sessions := time.NewTicker(sessionsEvery)
	defer sessions.Stop()
	files := time.NewTicker(pollEvery)
	defer files.Stop()
	// Say at once whether a pill could be shown. Listing the apps proves
	// nothing: spyder lets anyone do that.
	if err := link.Ready(ctx); err != nil {
		c.logf("review: NO PILL CAN BE SHOWN: %v", err)
	} else {
		c.logf("review: spyder lets this conductor call apps; waiting for %s to connect (the pill is up when this log says so)", c.run.App)
	}
	lastErr := ""
	look := func() {
		found, err := link.Sessions(ctx, c.run.App)
		if err != nil {
			if err.Error() != lastErr && ctx.Err() == nil {
				lastErr = err.Error()
				c.logf("review: %v", err)
			}
			return
		}
		if lastErr != "" {
			lastErr = ""
			c.logf("review: spyder answers again")
		}
		seen := map[string]bool{}
		clear(at)
		defer func() { c.setConnected(at) }()
		for _, s := range found {
			seen[s.ID] = true
			// An app that is on no device of the review's gets no call at
			// all: any call to one that dialled in mutes it, and none of
			// them is this review's to reach. One spyder has not finished
			// listing turns into a device on a later look.
			device := g.device(s.ID)
			if device == "" {
				if !left[s.ID] {
					left[s.ID] = true
					c.logf("review: app connected from %s, which is not one of the review's devices: left alone, no pill. Name the device in review.json, and for an app that dials in give its inventory entry attrs.tailnet", s.Device)
				}
				continue
			}
			at[device] = s
			if a, ok := live[s.ID]; ok {
				select {
				case <-a.done:
					delete(live, s.ID) // it gave up; attend it afresh
				default:
					continue
				}
			}
			actx, cancel := context.WithCancel(ctx)
			a := attended{cancel: cancel, done: make(chan struct{})}
			live[s.ID] = a
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(a.done)
				defer c.catch()
				c.attend(actx, link, s, device)
			}()
		}
		for id, a := range live {
			if !seen[id] {
				a.cancel()
				delete(live, id)
			}
		}
		for id := range left {
			if !seen[id] {
				delete(left, id)
			}
		}
	}
	if c.opt.Open != "" {
		for _, d := range c.cfg.Devices {
			if d.Spyder == "" {
				continue
			}
			if err := c.openOn(ctx, g, d); err != nil {
				c.logf("review: %s could not be opened on %s: %v", c.opt.Open, d.label(), err)
			}
			break
		}
	}
	look()
	for {
		select {
		case <-ctx.Done():
			var f fault
			if errors.As(context.Cause(ctx), &f) {
				return f
			}
			return nil
		case <-sessions.C:
			look()
		case <-files.C:
			c.Sync()
			workers.tend(ctx, c, g, at)
		}
	}
}

// fault is a panic in one of a run's goroutines.
type fault struct{ what any }

func (f fault) Error() string { return fmt.Sprintf("review: a fault in the conductor: %v", f.what) }

// catch keeps a fault in one run from taking the daemon down: the run stops
// being conducted, says so, and is taken up again (service.go). Every
// goroutine a conductor starts defers it.
func (c *Conductor) catch() {
	if p := recover(); p != nil {
		c.logf("review: a fault in run %d: %v\n%s", c.run.ID, p, debug.Stack())
		if c.crash != nil {
			c.crash(fault{p})
		}
	}
}

// setConnected takes note of the devices whose app is there.
func (c *Conductor) setConnected(at map[string]AppSession) {
	now := map[string]bool{}
	for d := range at {
		now[d] = true
	}
	c.mu.Lock()
	same := maps.Equal(now, c.connected)
	c.connected = now
	c.mu.Unlock()
	if !same {
		c.store.touched()
	}
}

// farewell takes the pill off every connected app once its run's conductor
// has ended: one left up would say that nobody answers.
func (c *Conductor) farewell(link Link) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*liftWait)
	defer cancel()
	g := c.guarded(link)
	found, err := g.Sessions(ctx, c.run.App)
	if err != nil {
		return
	}
	for _, s := range found {
		if g.device(s.ID) == "" {
			continue
		}
		g.Call(ctx, s.ID, "review_state", map[string]any{"run": 0})
		if s.DialIn {
			unmute(ctx, g, s) // the call mutes an app that dialled in
		}
	}
}

// openOn opens the app the run was started with on a device. Nobody's phone
// is taken from them for it.
func (c *Conductor) openOn(ctx context.Context, g *guard, d Device) error {
	p, err := g.phone(ctx, d.Name)
	if err != nil {
		return err
	}
	if g.Personal(p) {
		u, err := g.Use(ctx, p)
		switch {
		case err != nil:
			return err
		case !u.Awake || !u.AppKnown || !u.Home || u.Touched.IsZero() || time.Since(u.Touched) < leftAlone:
			return errors.New("it is somebody's own device, and it is not lying unused at its home screen: open the app by hand")
		}
	}
	_, err = g.Ask(ctx, "launch_app", map[string]any{"device": p.ID, "bundle_id": c.opt.Open, "owner": c.opt.Owner}, deviceWait)
	return err
}

// Reach says, for `spyder review status`, what stands between the run and a
// pill right now: whether spyder lets apps be called, and which of the
// review's devices has the app connected.
func (c *Conductor) Reach(ctx context.Context, link Link) string {
	var b strings.Builder
	g := c.guarded(link)
	if err := g.Ready(ctx); err != nil {
		fmt.Fprintf(&b, "NO PILL CAN BE SHOWN: %v\n", err)
	}
	found, err := g.Sessions(ctx, c.run.App)
	if err != nil {
		fmt.Fprintf(&b, "NO PILL CAN BE SHOWN: %v\n", err)
		return b.String()
	}
	for _, d := range c.cfg.Devices {
		if d.Spyder == "" {
			continue
		}
		if _, err := g.Identify(ctx, d.Spyder); err != nil && !appchannel.IsDialInDevice(d.Spyder) {
			fmt.Fprintf(&b, "%s cannot be told apart now: %v\n", d.label(), err)
		}
	}
	if len(found) == 0 {
		b.WriteString("no app connected: open the development build on the device\n")
	}
	for _, s := range found {
		device := g.device(s.ID)
		if device == "" {
			fmt.Fprintf(&b, "app connected from %s, which is not one of the review's devices: it gets no pill\n", s.Device)
			continue
		}
		st, err := g.State(ctx, s.ID)
		if s.DialIn {
			// Asking must not leave the game silent, answered or not; a
			// machine pass keeps it so, and the guard says which.
			if merr := unmute(ctx, g, s); merr != nil && !noMuteControl(merr) && !errors.Is(merr, errSoundHeld) {
				fmt.Fprintf(&b, "the game on %s may be silent: %v\n", device, merr)
			}
		}
		switch {
		case err != nil:
			fmt.Fprintf(&b, "app connected on %s, but it does not answer: %v\n", device, err)
		case st.Run != c.run.ID:
			fmt.Fprintf(&b, "app connected on %s, but it shows no pill for this run: is the conductor running?\n", device)
		default:
			fmt.Fprintf(&b, "app connected on %s, showing: %s\n", device, quoted(st.Pill))
		}
	}
	return b.String()
}

// unmute lifts the mute spyder puts on an app that dialled in when the
// first call reaches it.
func unmute(ctx context.Context, link Link, s AppSession) error {
	ctx, cancel := context.WithTimeout(ctx, liftWait)
	defer cancel()
	_, err := link.Call(ctx, s.ID, "audio_set_muted", map[string]any{"muted": false})
	return err
}

// noMuteControl says the app does not offer audio_set_muted. Spyder does not
// mute such an app, so there is nothing to lift.
func noMuteControl(err error) bool {
	return strings.Contains(err.Error(), "does not support") || strings.Contains(err.Error(), "does not advertise method")
}

// deviceFor is the configured device a session's app is on, or "": the one
// that is the same phone. An address that no inventory entry names can be
// matched only by a configuration that gives the address itself, and then it
// is shown the review, but nothing pins its sound.
func (c *Conductor) deviceFor(ctx context.Context, link Link, s AppSession) string {
	for _, d := range c.cfg.Devices {
		switch {
		case d.Spyder == "":
			continue
		case strings.EqualFold(d.Spyder, s.Device):
			return d.Name
		case s.Phone == Phone{}:
			continue
		}
		if p, err := link.Identify(ctx, d.Spyder); err == nil && p == s.Phone {
			return d.Name
		}
	}
	return ""
}

// attend is one app's side of the run, until its session ends.
func (c *Conductor) attend(ctx context.Context, link Link, s AppSession, device string) {
	label := device
	c.logf("review: %s attached (session %s)", label, s.ID)
	defer func() { c.logf("review: %s detached (session %s)", label, s.ID) }()

	var (
		boot      string
		checked   string // the process whose build has been asked for
		lastTap   uint64
		seq       uint64
		pending   *Show // what the app must be shown; nil once it has it
		speech    string
		quietFrom time.Time
		failing   string

		passKey  string    // what the pill was last told of the machine pass
		liftAt   time.Time // the last try at lifting spyder's mute
		noMute   bool      // the app has no mute to lift
		liftSaid bool      // that it cannot be lifted has been said
	)
	// Spyder mutes an app that dialled in when a call first reaches it, a
	// state read included, and the reviewer at the app must hear it. The mute
	// is lifted again and again, not once: one that spyder could not set at
	// the first call it sets at a later one.
	// The machine pass is silent, and lifts it itself at its end.
	lift := func() {
		if _, machine := c.passView(device); machine || !s.DialIn || noMute || time.Since(liftAt) < liftEvery {
			return
		}
		err := unmute(ctx, link, s)
		liftAt = time.Now()
		switch {
		case err == nil:
			liftSaid = false
		case ctx.Err() != nil, errors.Is(err, errSoundHeld):
		case noMuteControl(err):
			noMute = true
			c.logf("review: %s offers no audio_set_muted: its sound is left as it is", label)
		case !liftSaid:
			liftSaid = true
			c.logf("review: %s: the game may be silent: %v", label, err)
		}
	}
	// send shows the app one thing. A failure leaves it pending, so the
	// next pass tries again: the app is told by state, not by a message
	// that can be lost.
	send := func(show Show) {
		pending = &show
		var err error
		switch {
		case show.None:
			_, err = link.Call(ctx, s.ID, "review_state", map[string]any{"run": 0})
		case !show.Active:
			_, err = link.Call(ctx, s.ID, "review_state", map[string]any{"run": c.run.ID, "pill": show.Pill, "active": false, "word": show.Word})
		default:
			if c.opt.Quiet {
				show.Say = ""
			}
			seq++
			_, err = link.Call(ctx, s.ID, "review_step", map[string]any{
				"run": c.run.ID, "seq": seq, "pill": show.Pill, "say": show.Say, "caption": show.Caption})
		}
		if err != nil {
			if ctx.Err() == nil && err.Error() != failing {
				failing = err.Error()
				c.logf("review: %s: %v", label, err)
			}
			return
		}
		failing = ""
		pending = nil
		switch {
		case show.None:
			c.logf("review: %s shows no pill: no step names it", label)
		case !show.Active:
			c.logf("review: %s pill: %s", label, show.Pill)
		default:
			step := ""
			if show.Step != "" {
				step = " r:" + show.Step
			}
			words, how := show.Say, "says"
			if c.opt.Quiet {
				words, how = show.Caption, "shows"
			}
			c.logf("review: %s %s [%s%s]: %s", label, how, show.Pill, step, words)
		}
	}

	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		st, err := link.State(ctx, s.ID)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if quietFrom.IsZero() {
				quietFrom = time.Now()
			}
			if time.Since(quietFrom) >= awayAfter && failing == "" {
				failing = err.Error()
				c.logf("review: %s does not answer (in the background?): %v", label, err)
			}
			if strings.Contains(err.Error(), "no review slice") || strings.Contains(err.Error(), "no such session") ||
				strings.Contains(err.Error(), "stale session") {
				// The machine restarts the app: that session's end is no news.
				if _, running := c.passView(device); err.Error() != failing && !running {
					failing = err.Error()
					c.logf("review: %s: %v", label, err)
				}
				if !strings.Contains(err.Error(), "no review slice") {
					return // the session is gone; Conduct attends its successor
				}
			}
			// The read was a call whether or not it was answered. An app
			// that did not answer at all is tried once, and then when it does.
			if liftAt.IsZero() || !errors.Is(err, context.DeadlineExceeded) {
				lift()
			}
			continue
		}
		away := !quietFrom.IsZero() && time.Since(quietFrom) >= awayAfter
		quietFrom = time.Time{}
		if away {
			failing = ""
		}

		lift()

		// Each process is asked its build once, when no pass has it: what the
		// machine saw on another build is not known of this one.
		if st.Boot != checked {
			if ck := c.buildToAsk(device); ck != nil {
				m := c.machineOn(link, s, device, checksPath(c.list.Path))
				if build := m.build(ctx, ck); ctx.Err() == nil {
					c.sawBuild(device, build)
					checked = st.Boot
				}
			}
		}

		if st.Boot != boot {
			// A process this conductor has not met. Taps from before are
			// not acted on: nobody was there to hear them.
			restarted := st.Run != c.run.ID
			boot, lastTap, speech = st.Boot, st.TapCount, ""
			c.takePressed(device) // Attach shows where the walk stands now
			passKey, _ = c.passView(device)
			send(c.Attach(device, restarted))
			continue
		}
		// The machine pass moves by itself: the pill follows it, and when it
		// is over the device says what it found.
		if key, _ := c.passView(device); key != passKey {
			passKey = key
			send(c.Attach(device, false))
		}
		if pending != nil {
			send(*pending)
			continue
		}
		if show, ok := c.takePressed(device); ok {
			send(show)
		}
		for _, t := range st.Taps {
			if t.N <= lastTap {
				continue
			}
			lastTap = t.N
			c.logf("review: %s tapped %s", label, quoted(t.Button))
			send(c.Tap(device, t.Button))
		}
		if st.TapCount > lastTap {
			lastTap = st.TapCount // older than the app keeps: gone
		}
		if away && pending == nil {
			if show, ok := c.Return(device); ok {
				c.logf("review: %s is back", label)
				send(show)
			}
		}
		if st.Speech != speech {
			speech = st.Speech
			switch st.Speech {
			case "finished":
				c.logf("review: %s spoke it to the end", label)
			case "failed":
				c.logf("review: %s cannot speak: %s (the caption stays up)", label, quoted(st.SpeechError))
			}
			if st.VolumeZero && (st.Speech == "speaking" || st.Speech == "finished") {
				c.logf("review: %s has its volume at zero (the caption stays up, the pill says so)", label)
			}
		}
	}
}
