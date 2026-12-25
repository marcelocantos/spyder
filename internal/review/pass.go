// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The machine pass: the steps a machine can do and judge alone are done by
// it, on the reviewer's device and build, before the reviewer's own. Where a pass stands is a
// row (review_pass); what it saw is rows (review_check); a step it passed is
// a verdict like any other, and is ticked by the same writer.

// Options are how a run is conducted.
type Options struct {
	// Quiet: nothing is spoken; the captions stay.
	Quiet bool
	// Owner is the spyder reservation the devices are held under, if any.
	Owner string
	// Open is an app to open on the first device when the conductor starts.
	Open string
	// Facts are the conductor's, for check and prove, which open no run of
	// their own: with them they leave a machine pass its device and sound.
	Facts *Store
	// Plays is the device that plays a checklist's word in an open run, or
	// "": check and prove may have the word played by another.
	Plays func(run *Run, word string) string
}

func (o RunOptions) options() Options { return Options{Quiet: o.Quiet, Owner: o.Owner} }

// Use sets the options, before Conduct.
func (c *Conductor) Use(o Options) { c.opt = o }

// livePass is a pass that is being done now.
type livePass struct {
	at, of int
	stop   bool // a tap asked for it to end after this step
}

// loadChecks reads the checks file again if it changed. One that cannot be
// used leaves the run with no checks, every step by eye, and says why.
func (c *Conductor) loadChecks() {
	path := checksPath(c.list.Path)
	stamp := stampOf(path)
	if stamp == c.checksStamp {
		return
	}
	c.checksStamp = stamp
	checks, err := ReadChecks(path)
	if err == nil && checks != nil {
		err = errors.Join(checks.against(c.list), checks.of(c.run.App))
	}
	c.checks, c.checksProblem = checks, ""
	if err != nil {
		c.checks, c.checksProblem = nil, err.Error()
		c.logf("review: CHECKS NOT LOADED, every step is by eye:\n%v", err)
	}
}

// loadMachine reads the machine's rows.
func (c *Conductor) loadMachine() error {
	var err error
	if c.seen, err = c.store.Checks(c.run.ID); err != nil {
		return err
	}
	c.passes, err = c.store.Passes(c.run.ID)
	return err
}

func (c *Conductor) setPass(device string, p PassFact) {
	c.passes[device] = p
	if err := c.store.SetPass(c.run.ID, device, p); err != nil {
		c.logf("review: the machine pass cannot be recorded: %v", err)
	}
}

// machineSays is what became of a step's checks on a device; empty when the
// machine has not done it.
func (c *Conductor) machineSays(step, device string) string {
	rows := c.seen[step][device]
	if len(rows) == 0 {
		return ""
	}
	rs := make([]Result, len(rows))
	for i, r := range rows {
		rs[i] = r.Result
	}
	return worst(rs)
}

// automatic are the steps the machine does on a device, in the order it does
// them: the checklist's, with those that wait at the end.
func (c *Conductor) automatic(device string) []*Step { return c.automaticIn(c.checks, device) }

func (c *Conductor) automaticIn(checks *Checks, device string) []*Step {
	var quick, slow []*Step
	for i := range c.list.Steps {
		s := &c.list.Steps[i]
		ck := checks.step(s.ID)
		if s.ID == "" || s.ByHand || ck.Kind() != StepAuto || !s.On(device, c.first()) {
			continue
		}
		if ck.waits() >= slowFrom {
			slow = append(slow, s)
		} else {
			quick = append(quick, s)
		}
	}
	return append(quick, slow...)
}

// todo are the automatic steps nobody has decided and the machine has not
// done.
func (c *Conductor) todo(device string) []*Step { return c.todoIn(c.checks, device) }

func (c *Conductor) todoIn(checks *Checks, device string) []*Step {
	var out []*Step
	for _, s := range c.automaticIn(checks, device) {
		v := c.facts[s.ID][device].Verdict
		if (v == VerdictNone || v == VerdictSkipped) && c.machineSays(s.ID, device) == "" {
			out = append(out, s)
		}
	}
	return out
}

// machineHas says a step is not the reviewer's to walk: the machine passed
// it or has yet to do it, or it restates other steps.
func (c *Conductor) machineHas(s *Step, device string) bool {
	f := c.facts[s.ID][device]
	if f.Verdict == VerdictPassed && (f.By == ByMachine || f.By == ByNeeds) {
		return true
	}
	if f.Verdict != VerdictNone {
		return false
	}
	switch c.checks.step(s.ID).Kind() {
	case StepNeeds:
		return true
	case StepAuto:
		return c.machineSays(s.ID, device) == ""
	}
	return false
}

// restate gives the restatements their verdicts, which follow from other
// steps' and are never given by anyone. It says whether it changed one.
func (c *Conductor) restate() (bool, error) {
	if c.checks == nil {
		return false, nil
	}
	changed := false
	for i := range c.list.Steps {
		s := &c.list.Steps[i]
		ck := c.checks.step(s.ID)
		if ck.Kind() != StepNeeds {
			continue
		}
		all := true
		for _, id := range ck.Needs {
			need := c.list.Step(id)
			all = all && need != nil && c.want(need)
		}
		for _, d := range s.DevicesOf(c.first()) {
			f := c.facts[s.ID][d]
			verdict := ""
			switch {
			case all && (f.Verdict == VerdictNone || f.Verdict == VerdictByHand):
				verdict = VerdictPassed
			case !all && f.By == ByNeeds:
				verdict = VerdictNone
			default:
				continue
			}
			by := ByNeeds
			if verdict == VerdictNone {
				by = ""
			}
			if err := c.store.SetPassed(c.run.ID, s.ID, d, verdict, by, "", c.now()); err != nil {
				return false, err
			}
			changed = true
		}
	}
	return changed, nil
}

// passing says the machine has a device's app, or has yet to put it back.
func (c *Conductor) passing(device string) bool {
	s := c.passes[device].State
	return s == PassRunning || s == PassRestoring
}

// passView says whether a machine pass is under way on a device, with a word
// that changes when what the device should show of it does. The end of a pass
// changes it too, or one that began and ended between two looks would have
// its report shown to nobody.
func (c *Conductor) passView(device string) (key string, running bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.passing(device) {
		return c.passShow(device).Pill, true
	}
	return fmt.Sprintf("%d over", c.over[device]), false
}

// passShow is the pill during a pass. It is the closed pill: one tap on it
// says "begin", and that ends the pass.
func (c *Conductor) passShow(device string) Show {
	live := c.live[device]
	switch {
	case c.passes[device].State == PassRestoring:
		return Show{Pill: "Putting back"}
	case live == nil || live.at == 0:
		return Show{Pill: "Checking", Word: "Tap to stop"}
	case live.stop:
		return Show{Pill: "Stopping"}
	}
	return Show{Pill: fmt.Sprintf("Checking %d/%d", live.at, live.of)}
}

// startPass gives a device's app to the machine.
func (c *Conductor) startPass(device string) Show {
	c.live[device] = &livePass{of: len(c.todo(device))}
	c.setPass(device, PassFact{State: PassRunning, Begun: c.now()})
	return c.passShow(device)
}

// Arm has the machine pass begin by itself, once, on each device that has
// steps for the machine, when its app is next connected. steps is how many it
// has to do; again, how many it has done that it does again if the app turns
// out to be another build, which is not known until then.
func (c *Conductor) Arm() (steps, again int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, d := range c.cfg.Devices {
		if d.Spyder == "" || c.passing(d.Name) {
			continue
		}
		todo, done := len(c.todo(d.Name)), 0
		if c.checks != nil && c.checks.Build != nil {
			for _, s := range c.automatic(d.Name) {
				if c.machineSays(s.ID, d.Name) != "" {
					done++
				}
			}
		}
		if todo+done > 0 {
			steps, again = steps+todo, again+done
			c.setPass(d.Name, PassFact{State: PassArmed})
		}
	}
	return steps, again
}

// adoptPasses takes up what a conductor before this one left: a pass it was
// in the middle of is over, and the app has yet to be put back.
func (c *Conductor) adoptPasses() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for d, p := range c.passes {
		if p.State == PassRunning {
			p.State, p.Why = PassRestoring, whyStopped
			c.setPass(d, p)
		}
	}
}

const (
	whyStopped = "it was stopped on the Mac"
	whyTapped  = "you tapped the pill"
	whyDied    = "the app stopped"
)

// hasWork says a device's pass is armed or under way.
func (c *Conductor) hasWork(device string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.passes[device].State == PassArmed || c.passing(device)
}

// freshen looks at an armed device's build before what is left for the
// machine is counted: on a new one, what it did is to do again. It is false
// while the app does not answer.
func (c *Conductor) freshen(ctx context.Context, link Link, s AppSession, device string) bool {
	ck := c.buildToAsk(device)
	if ck == nil {
		return true
	}
	if _, err := link.State(ctx, s.ID); err != nil {
		return false
	}
	build := c.machineOn(link, s, device, checksPath(c.list.Path)).build(ctx, ck)
	if ctx.Err() != nil {
		return false
	}
	c.sawBuild(device, build)
	return true
}

// owedWork says whether a device's app is the machine's to work now.
func (c *Conductor) owedWork(device string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.passes[device].State == PassArmed {
		if len(c.todo(device)) == 0 {
			c.setPass(device, PassFact{State: PassEnded})
			return false
		}
		c.startPass(device)
	}
	return c.passing(device)
}

// machineOn is a machine for one session of the app.
func (c *Conductor) machineOn(link Link, s AppSession, device, checks string) *machine {
	d, _ := c.device(device)
	// Verbs go to the phone the session is on, by its hardware id, whatever
	// else the configured name (a model, say) might come to match.
	name := s.Phone.ID
	if name == "" {
		name = d.Spyder
	}
	m := newMachine(link, name, c.opt.Owner, checks, func(ctx context.Context, old string) (AppSession, error) {
		found, err := link.Sessions(ctx, c.run.App)
		if err != nil {
			return AppSession{}, err
		}
		for _, f := range found {
			if f.ID != old && f.Bundle == s.Bundle && c.deviceFor(ctx, link, f) == device {
				return f, nil
			}
		}
		return AppSession{}, errors.New("not connected")
	})
	m.session = s
	m.buildWait = c.buildWait
	return m
}

// conductPass does what a device's pass has left to do: its steps, and
// putting the app back. It has the device's sound while it does.
func (c *Conductor) conductPass(ctx context.Context, g *guard, s AppSession, device string) {
	release, err := g.takeSound(ctx, device)
	if err != nil {
		c.logf("review: %s: the machine pass cannot have the device: %v", device, err)
		why := whyStopped
		if errors.Is(err, errSoundUnpinned) {
			why = errSoundUnpinned.Error()
		}
		c.endPass(device, why, true)
		return
	}
	defer release()
	// One snapshot of the checks does the whole pass: the file may be saved,
	// or broken, while it runs.
	c.mu.Lock()
	checks, pass := c.checks, c.passes[device]
	c.mu.Unlock()
	if checks == nil {
		c.endPass(device, "the checks are not loaded", false)
		return
	}
	mine := g.holding(device)
	m := c.machineOn(mine, s, device, checks.Path)
	// On a device somebody uses as their own the pass is watched: it ends the
	// moment they want it.
	steps := ctx
	p, personal := g.personal(ctx, device)
	if personal {
		since := time.Now().Add(beginGrace)
		if pass.State != PassRunning {
			since = time.Now().Add(-recentUse)
		}
		w := newWatch(g, mine, p, s.Bundle, since)
		var end context.CancelCauseFunc
		steps, end = context.WithCancelCause(ctx)
		defer end(nil)
		w.stop = end
		m.verbs = w
		if pass.State == PassRunning {
			watching, done := context.WithCancel(ctx)
			gone := make(chan struct{})
			go func() { defer close(gone); w.run(watching) }()
			defer func() { done(); <-gone }()
		}
	}
	if pass.State == PassRunning {
		m.pictures = filepath.Join(filepath.Dir(c.store.path), "pictures", fmt.Sprintf("run%d", c.run.ID), device)
		if err := os.MkdirAll(m.pictures, 0o700); err != nil {
			c.logf("review: no pictures of failures: %v", err)
			m.pictures = ""
		}
		if !c.passSteps(steps, m, checks, device) {
			return // nothing to put back now
		}
	}
	c.putBack(ctx, m, checks, device, personal)
}

const (
	whyUnmuted = "the game could not be muted"
	whyNoBuild = "the app's build could not be read"
)

// passSteps does the steps. It is false when there is nothing to put back
// now: the app died, or the pass ended before it changed anything.
func (c *Conductor) passSteps(ctx context.Context, m *machine, checks *Checks, device string) bool {
	begun := time.Now()
	heard := false
	// quit ends a pass that has run no step: the app is as it was but for the
	// sound, which is given back.
	quit := func(why string) bool {
		if ctx.Err() != nil {
			why = whyCut(ctx)
		}
		c.logf("review: %s: the machine pass cannot begin: %s", device, why)
		if heard {
			bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), liftWait)
			defer cancel()
			if _, err := m.call(bg, "audio_set_muted", map[string]any{"muted": false}); err != nil && !noMuteControl(err) {
				c.logf("review: %s: the game may be left silent: %v", device, err)
			}
		}
		c.endPass(device, why, true)
		return false
	}
	err := m.front(ctx)
	if ctx.Err() != nil {
		return quit(whyStopped)
	}
	if err != nil {
		c.logf("review: %s: the machine pass cannot begin: %v", device, err)
		c.passOver(device, whyDied)
		return false
	}
	heard = m.session.DialIn // its first call has muted it already
	if v, err := m.call(ctx, "audio_status", nil); err == nil && field(v, "muted") == false {
		heard = true
	}
	// What is to be given back is recorded before anything is changed.
	c.notePass(device, func(p *PassFact) { p.Heard = heard })
	if err := m.hush(ctx); err != nil {
		c.logf("review: %s: %v", device, err)
		return quit(whyUnmuted)
	}
	build := ""
	if checks.Build != nil {
		build = m.build(ctx, checks.Build)
		if ctx.Err() != nil {
			return quit(whyStopped)
		}
		c.sawBuild(device, build)
		if build == "" {
			return quit(whyNoBuild) // a verdict names the build it is good for
		}
	}
	c.notePass(device, func(p *PassFact) { p.Build = build })
	c.logf("review: %s: the machine pass begins, on build %s", device, quoted(build))
	for {
		id, why := c.nextForMachine(checks, device)
		if ctx.Err() != nil {
			why = whyCut(ctx)
		}
		if id == "" || why != "" {
			c.logf("review: %s: the machine pass took %s", device, time.Since(begun).Round(time.Second))
			c.passOver(device, why)
			return true
		}
		// The app is muted again before each step: it may have been started
		// again, and no step is run on a game that might be heard.
		if err := m.hush(ctx); err != nil && ctx.Err() == nil {
			c.logf("review: %s: %v", device, err)
			if errors.Is(err, errGone) {
				c.passOver(device, whyDied)
				return false
			}
			c.passOver(device, whyUnmuted)
			return true
		}
		if ctx.Err() != nil {
			continue // stopped while muting: no step is started
		}
		from := time.Now()
		out := m.run(ctx, checks.step(id), false)
		if ctx.Err() != nil {
			continue // cut off in the middle: nothing is known of this step
		}
		c.judged(device, id, build, out)
		c.logf("review: %s r:%s %s in %s%s", device, id, out.State, time.Since(from).Round(10*time.Millisecond), out.told())
		if out.Gone {
			c.passOver(device, whyDied)
			return false
		}
	}
}

// notePass changes what is recorded of a device's pass.
func (c *Conductor) notePass(device string, change func(*PassFact)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.passes[device]
	change(&p)
	c.setPass(device, p)
}

// told is what a log line says of an outcome that is not a pass.
func (o Outcome) told() string {
	if o.State == CheckMet {
		return ""
	}
	r := o.failed()
	if r.Looked != "" {
		return fmt.Sprintf(": expected %s; %s is %s", r.Said, r.Looked, r.Seen)
	}
	return fmt.Sprintf(": expected %s; %s", r.Said, r.Seen)
}

// buildWait is how long an app is given to say what build it is: one that has
// just started may be loading still.
const buildWait = 10 * time.Second

// build is what names the app's build, or "" when the app will not say.
func (m *machine) build(ctx context.Context, c *Check) string {
	if c == nil {
		return ""
	}
	wait := m.buildWait
	if wait == 0 {
		wait = buildWait
	}
	until := time.Now().Add(wait)
	for {
		fact, err := m.fact(ctx, c.Probe)
		if errors.Is(err, errGone) {
			return ""
		}
		if err == nil {
			v, _ := c.value(ctx, fact, nil, nil)
			if s, _ := v.(string); s != "" {
				return s
			}
		}
		if time.Now().After(until) || pause(ctx, lookEvery) != nil {
			return ""
		}
	}
}

// nextForMachine is the step to do now, or why there is none: empty when all
// are done.
func (c *Conductor) nextForMachine(checks *Checks, device string) (id, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live[device]
	todo := c.todoIn(checks, device)
	if len(todo) == 0 {
		return "", ""
	}
	if live.stop {
		return "", whyTapped
	}
	live.at++
	live.of = live.at - 1 + len(todo)
	p := c.passes[device]
	p.Step = todo[0].ID
	c.setPass(device, p)
	return p.Step, ""
}

// judged records what a step's checks saw, and the verdict and the tick that
// follow when all were met.
func (c *Conductor) judged(device, id, build string, out Outcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.store.SetChecks(c.run.ID, id, device, build, out.Checks, c.now())
	if err == nil && out.State == CheckMet {
		err = c.store.SetPassed(c.run.ID, id, device, VerdictPassed, ByMachine, build, c.now())
	}
	if err != nil {
		c.logf("review: what the machine saw cannot be recorded: %v", err)
	}
	c.settle()
}

// passOver ends the steps of a pass. The app has yet to be put back.
func (c *Conductor) passOver(device, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.passes[device]
	p.State, p.Why = PassRestoring, why
	c.setPass(device, p)
	delete(c.live, device)
}

// putBackWait bounds putting the app back when the command is being stopped.
const putBackWait = 15 * time.Second

// putBack does the file's restore and lets the game be heard again. When the
// app is not there, it is done when it is.
// A personal device is not made to show the app: it is put back when it is
// there to be.
func (c *Conductor) putBack(ctx context.Context, m *machine, checks *Checks, device string, personal bool) {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), putBackWait)
		defer cancel()
	}
	there := m.front
	if personal {
		there = m.present
	}
	if err := there(ctx); err != nil {
		if !errors.Is(err, errGone) && ctx.Err() == nil {
			c.wait(device, "the app cannot be put back yet: "+err.Error())
		}
		return
	}
	c.mu.Lock()
	p := c.passes[device]
	c.mu.Unlock()
	why := p.Why
	said := func(s string) string { return strings.TrimPrefix(why+"; "+s, "; ") }
	failed := m.restore(ctx, checks, p.Heard || m.session.DialIn)
	switch {
	case errors.Is(failed, errGone) || ctx.Err() != nil:
		return
	case errors.Is(failed, errUnmuted):
		c.logf("review: %s: %v", device, failed)
		why = said(whyUnmuted + ", so the app was not put back")
	case failed != nil:
		c.logf("review: %s: the app could not be put back as it was: %v", device, failed)
		why = said("the app could not be put back as it was")
	}
	c.endPass(device, why, p.Why == whyDied || p.Why == whyStopped || strings.HasPrefix(p.Why, whyInUse))
}

// errUnmuted says the app could not be muted, so nothing was done to it.
var errUnmuted = errors.New(whyUnmuted)

// restore does the file's restore on a muted app, and with heard lets it be
// heard again. errGone says the app stopped on the way.
func (m *machine) restore(ctx context.Context, checks *Checks, heard bool) error {
	if err := m.hush(ctx); err != nil {
		if errors.Is(err, errGone) {
			return err
		}
		return fmt.Errorf("%w: %w", errUnmuted, err)
	}
	var failed error
	for _, it := range checks.Restore {
		if err := m.do(ctx, it); err != nil {
			if errors.Is(err, errGone) || ctx.Err() != nil {
				return errors.Join(err, ctx.Err())
			}
			failed = errors.Join(failed, err)
		}
	}
	if heard {
		if _, err := m.call(ctx, "audio_set_muted", map[string]any{"muted": false}); err != nil && !noMuteControl(err) {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// endPass ends a pass. The device stands at the report of it, and says it at
// once, unless the app died or the command was stopped: then nobody is known
// to be there, and the pill waits for a tap.
func (c *Conductor) endPass(device, why string, waits bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.passes[device]
	p.State, p.Why, p.Ended = PassEnded, why, c.now()
	c.setPass(device, p)
	delete(c.live, device)
	delete(c.waits, device)
	c.over[device]++
	place, _, err := c.store.PlaceOf(c.run.ID, device)
	if err != nil {
		c.logf("review: %v", err)
	}
	place.Kind, place.Step, place.Walking = KindReport, "", !waits
	c.setPlace(device, place)
	c.logf("review: %s: %s", device, c.report(device))
	if c.needs != nil {
		go c.needs(device, c.report(device))
	}
}

// sawBuild takes note of the build a device's app is, for checks that name
// one. What the machine saw on another build is no longer known of this one:
// those steps are open again. An app that will not say its build ("") may be
// any, so what was seen is not known of it either. The reviewer's verdicts
// stand.
func (c *Conductor) sawBuild(device, build string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stale := 0
	for step, on := range c.seen {
		rows := on[device]
		if len(rows) == 0 || rows[0].Build == build {
			continue
		}
		stale++
		err := c.store.DropChecks(c.run.ID, step, device)
		if err == nil && c.facts[step][device].By == ByMachine {
			err = c.store.SetPassed(c.run.ID, step, device, VerdictNone, "", "", c.now())
		}
		if err != nil {
			c.logf("review: %v", err)
		}
	}
	if stale == 0 {
		return
	}
	now := "has a new build, " + quoted(build)
	if build == "" {
		now = "does not say its build"
	}
	c.logf("review: %s %s: %s the machine did on the old one open again", device, now, plural(stale, "step", "steps"))
	if p := c.passes[device]; p.State == PassEnded {
		p.State, p.Why, p.Step = "", "", ""
		c.setPass(device, p)
	}
	c.settle()
}

// buildToAsk is how to ask a device's app for its build, when anything the
// machine saw there would be stale on another; else nil.
func (c *Conductor) buildToAsk(device string) *Check {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checks == nil || c.passing(device) {
		return nil
	}
	for _, on := range c.seen {
		if len(on[device]) > 0 {
			return c.checks.Build
		}
	}
	return nil
}

// hush mutes the app the machine is about to work. An app with no mute to set
// is left as it is.
func (m *machine) hush(ctx context.Context) error {
	if _, err := m.call(ctx, "audio_set_muted", map[string]any{"muted": true}); err != nil && !noMuteControl(err) {
		return err
	}
	return nil
}

// ── what it found, in words ────────────────────────────────────────

// tally counts a device's automatic steps by what became of them.
type tally struct {
	passed, failed, unjudged, left int
	// byEye are the steps the machine failed and the reviewer passed.
	byEye []string
}

func (c *Conductor) tally(device string) tally {
	var t tally
	for _, s := range c.automatic(device) {
		f, says := c.facts[s.ID][device], c.machineSays(s.ID, device)
		switch {
		case f.Verdict == VerdictPassed && f.By == ByMachine:
			t.passed++
		case says == CheckBroken && f.Verdict == VerdictPassed:
			t.byEye = append(t.byEye, s.ID)
		case f.Verdict == VerdictPassed || f.Verdict == VerdictFinding:
		case says == CheckBroken:
			t.failed++
		case says != "":
			t.unjudged++
		default:
			t.left++
		}
	}
	return t
}

// String is the tally as a pill has room for it: it is what somebody who put
// the device down finds on it.
func (t tally) String() string {
	out := fmt.Sprintf("%d passed", t.passed)
	if t.failed > 0 {
		out += fmt.Sprintf(", %d failed", t.failed)
	}
	if t.left > 0 {
		out += fmt.Sprintf(", %d left", t.left)
	}
	return out
}

// report is what a device says when its machine pass is over.
func (c *Conductor) report(device string) string {
	t, p := c.tally(device), c.passes[device]
	var b strings.Builder
	if p.Why != "" {
		fmt.Fprintf(&b, "The machine pass ended early: %s. ", p.Why)
	}
	fmt.Fprintf(&b, "The machine passed %s.", plural(t.passed, "step", "steps"))
	if t.failed > 0 {
		fmt.Fprintf(&b, " %d failed, and %s first.", t.failed, map[bool]string{true: "comes", false: "come"}[t.failed == 1])
	}
	if t.unjudged > 0 {
		fmt.Fprintf(&b, " %d could not be judged, and %s with yours.", t.unjudged, map[bool]string{true: "is", false: "are"}[t.unjudged == 1])
	}
	if t.left > 0 {
		fmt.Fprintf(&b, " %d %s left for the machine, after yours.", t.left, map[bool]string{true: "is", false: "are"}[t.left == 1])
	}
	switch n := c.left(device); {
	case n > 0:
		fmt.Fprintf(&b, " %s for you. Tap next.", plural(n, "step", "steps"))
	case t.left > 0:
		b.WriteString(" Nothing needs you. Tap next, twice, to let the machine go on.")
	default:
		b.WriteString(" Nothing needs you.")
	}
	return b.String()
}

var (
	notWords = regexp.MustCompile(`[\[\]{}"\\]+`)
	nullWord = regexp.MustCompile(`\bnull\b`)
)

// maxSpoken bounds how much of what a check saw is read out.
const maxSpoken = 160

// spoken is a value as a voice can say it.
func spoken(s string) string {
	s = nullWord.ReplaceAllString(s, "nothing")
	s = strings.ReplaceAll(notWords.ReplaceAllString(s, ""), ",", ", ")
	s = strings.ReplaceAll(strings.ReplaceAll(s, ":", " "), "_", " ")
	if s = strings.Join(strings.Fields(s), " "); s == "" {
		return "nothing"
	}
	if len(s) > maxSpoken {
		s = strings.ToValidUTF8(s[:maxSpoken], "") + ", and more"
	}
	return s
}

// failure words a step the machine failed, after the step's own words.
func (c *Conductor) failure(step, device string) string {
	if c.machineSays(step, device) != CheckBroken {
		return ""
	}
	for _, r := range c.seen[step][device] {
		if r.State != CheckBroken {
			continue
		}
		expected := ""
		if r.Said != r.source() {
			expected = " It expected: " + strings.TrimRight(r.Said, ".") + "."
		}
		return "The machine checked this, and it failed." + expected + " It saw: " + spoken(r.Seen) + ". Have a look."
	}
	return ""
}

// source tells a check's filter from words written for people: a check with
// nothing said is named by its filter, and that is not read out.
func (r CheckFact) source() string {
	if where, _, ok := strings.Cut(r.Said, " | "); ok {
		if _, err := parseProbe(where); err == nil {
			return r.Said
		}
	}
	return ""
}

// machineStatus is the machine's part of `spyder review status`.
func (c *Conductor) machineStatus(b *strings.Builder, d Device) {
	if len(c.automatic(d.Name)) == 0 {
		return
	}
	t, p := c.tally(d.Name), c.passes[d.Name]
	fmt.Fprintf(b, "%s by the machine: %d passed, %d failed, %d could not be judged, %d to do", d.label(), t.passed, t.failed, t.unjudged, t.left)
	switch p.State {
	case PassArmed:
		if why := c.waits[d.Name]; why != "" {
			fmt.Fprintf(b, " (waits: %s)", why)
			break
		}
		b.WriteString(" (begins when the app connects)")
	case PassRunning:
		fmt.Fprintf(b, " (at it now: r:%s)", p.Step)
	case PassRestoring:
		b.WriteString(" (over; the app is put back when it is next there)")
	case PassEnded:
		if p.Why != "" {
			fmt.Fprintf(b, " (ended early at r:%s: %s)", p.Step, p.Why)
		}
	}
	b.WriteString("\n")
	for _, group := range []struct{ state, head string }{
		{CheckBroken, "failed"}, {CheckVoid, "proved nothing"}, {CheckCannot, "could not be looked at"},
	} {
		for _, s := range c.automatic(d.Name) {
			if c.machineSays(s.ID, d.Name) != group.state {
				continue
			}
			for _, r := range c.seen[s.ID][d.Name] {
				if r.State != group.state {
					continue
				}
				head := group.head
				if c.facts[s.ID][d.Name].Verdict == VerdictPassed {
					head += ", and you passed it by eye"
				}
				fmt.Fprintf(b, "  r:%s %s: expected %s; saw %s", s.ID, head, r.Said, r.Seen)
				if r.Looked != "" {
					fmt.Fprintf(b, " (%s)", r.Looked)
				}
				if r.Picture != "" {
					fmt.Fprintf(b, " [%s]", r.Picture)
				}
				b.WriteString("\n")
			}
		}
	}
}

// ── the passes under way ───────────────────────────────────────────

// tryAgain is how soon a pass that could not do its work tries once more.
const tryAgain = 2 * time.Second

// passWorkers runs at most one worker for each device.
type passWorkers struct {
	mu   sync.Mutex
	busy map[string]bool
	wg   sync.WaitGroup
}

// tend starts the work each connected device's pass has left.
func (w *passWorkers) tend(ctx context.Context, c *Conductor, g *guard, at map[string]AppSession) {
	for device, s := range at {
		w.mu.Lock()
		busy := w.busy[device]
		w.mu.Unlock()
		if busy || !c.hasWork(device) {
			continue
		}
		w.mu.Lock()
		w.busy[device] = true
		w.mu.Unlock()
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			defer c.catch()
			defer func() {
				w.mu.Lock()
				delete(w.busy, device)
				w.mu.Unlock()
			}()
			if !c.mayBegin(ctx, g, s, device) {
				pause(ctx, 2*time.Second)
				return
			}
			if !c.freshen(ctx, g, s, device) || !c.owedWork(device) {
				return
			}
			c.conductPass(ctx, g, s, device)
			// What could not be done now is tried again, and not as fast
			// as a device can refuse it.
			if c.hasWork(device) {
				pause(ctx, tryAgain)
			}
		}()
	}
}
