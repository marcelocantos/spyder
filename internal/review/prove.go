// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// This file is what keeps a checks file honest: `spyder review check` holds
// it against what the app says it has, and `spyder review prove` runs every
// automatic step with its fault in place, to see it fail.

// CountKinds says how many of app's steps are of each kind. It fails, naming
// every line, on a checks file a run would not use.
func CountKinds(cfg Config, app string) (string, error) {
	list, checks, err := readBoth(cfg, app)
	if err != nil {
		return "", err
	}
	if checks == nil {
		return fmt.Sprintf("no checks file (%s): every step is by eye\n", checksPath(list.Path)), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s:\n", checks.Path)
	n := map[string]int{}
	for _, s := range list.Steps {
		n[checks.step(s.ID).Kind()]++
	}
	for _, k := range []string{StepAuto, StepNeeds, StepAct, StepJudge, StepWaiting, StepHuman} {
		fmt.Fprintf(&b, "%5d %s\n", n[k], k)
	}
	for _, id := range checks.ids() {
		if w := checks.Steps[id].Waits; w != "" {
			fmt.Fprintf(&b, "      r:%s waits for %s\n", id, w)
		}
	}
	return b.String(), nil
}

func readBoth(cfg Config, app string) (*Checklist, *Checks, error) {
	path := cfg.Checklists[app]
	if path == "" {
		return nil, nil, fmt.Errorf("review: no checklist is configured for %s", app)
	}
	list, err := ReadChecklist(path)
	if err != nil {
		return nil, nil, err
	}
	checks, err := ReadChecks(checksPath(path))
	if err != nil || checks == nil {
		return list, nil, err
	}
	return list, checks, errors.Join(checks.against(list), checks.of(app))
}

// ErrNotConnected says there is no app to hold a checks file against.
var ErrNotConnected = errors.New("no development build of the app is connected on one of the review's devices")

// reach finds the app on one of the configured devices, for work outside a
// run. What it returns works it through the review's guard.
func reach(ctx context.Context, cfg Config, link Link, opt Options, app, checks string) (*guard, *machine, error) {
	c := &Conductor{cfg: cfg, run: &Run{App: app}, store: opt.Facts, opt: opt, logf: func(string, ...any) {}}
	g := c.guarded(link)
	found, err := g.Sessions(ctx, app)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range found {
		if d := g.device(s.ID); d != "" {
			return g, c.machineOn(g, s, d, checks), nil
		}
	}
	return nil, nil, ErrNotConnected
}

// CheckApp holds app's checks file against the running app: every method,
// slice, path and target it names must be one the app has.
func CheckApp(ctx context.Context, link Link, cfg Config, opt Options, app string) (string, error) {
	_, checks, err := readBoth(cfg, app)
	if err != nil || checks == nil {
		return "", err
	}
	g, m, err := reach(ctx, cfg, link, opt, app, checks.Path)
	if err != nil {
		return "", err
	}
	if m.session.DialIn {
		// Asking must not leave the reviewer's game silent. A machine pass
		// under way keeps it so: the guard refuses then.
		defer unmute(context.WithoutCancel(ctx), g, m.session)
	}
	has, err := m.advertised(ctx, checks)
	if err != nil {
		return "", err
	}
	if err := errors.Join(checks.fit(has), m.files(ctx, checks)); err != nil {
		return "", err
	}
	return fmt.Sprintf("held against %s %s on %s: every method, slice, path and target it names is there\n",
		m.session.Bundle, m.build(ctx, checks.Build), m.device), nil
}

// files names every file probe whose file cannot be read: it is in the app's
// repository, not in the app.
func (m *machine) files(ctx context.Context, checks *Checks) error {
	var errs []error
	said := map[string]bool{}
	checks.eachCheck(func(_ string, c *Check) {
		if c.Probe.Kind != "file" || said[c.Probe.Arg] {
			return
		}
		said[c.Probe.Arg] = true
		if _, err := m.fact(ctx, c.Probe); err != nil {
			errs = append(errs, &ParseError{checks.Path, c.Line, fmt.Sprintf("%s: %v", c.Probe, err)})
		}
	})
	return errors.Join(errs...)
}

// advertised is what an app says it has.
type advertised struct {
	methods map[string]bool
	slices  map[string]*shape
	targets map[string]bool
}

func (m *machine) advertised(ctx context.Context, checks *Checks) (*advertised, error) {
	has := &advertised{methods: map[string]bool{}, slices: map[string]*shape{}, targets: map[string]bool{"outside": true}}
	v, err := m.app(ctx, "app_methods", map[string]any{}, callWait)
	if err != nil {
		return nil, err
	}
	for _, e := range list(field(v, "methods")) {
		if name, ok := field(e, "name").(string); ok {
			has.methods[name] = true
		}
	}
	if v, err = m.app(ctx, "app_state_slices", map[string]any{}, callWait); err != nil {
		return nil, err
	}
	for _, e := range list(field(v, "slices")) {
		name, _ := field(e, "name").(string)
		has.slices[name] = shapeOf(field(e, "example"))
	}
	// An example shows one state and the running app another: a path in
	// either is a path.
	used := map[string]bool{"hit_targets": true, "layout": true}
	checks.eachCheck(func(_ string, c *Check) {
		if c.Probe.Kind == "slice" {
			for _, n := range c.Probe.Names {
				used[n] = true
			}
		}
	})
	now := map[string]any{}
	for name := range used {
		if has.slices[name] == nil {
			continue
		}
		if now[name], err = m.slice(ctx, name); err != nil {
			return nil, fmt.Errorf("the %s slice: %w", name, err)
		}
		has.slices[name] = has.slices[name].with(shapeOf(now[name]), false)
	}
	for _, e := range slices.Concat(list(field(now["hit_targets"], "targets")), list(field(now["layout"], "elements"))) {
		if id, ok := field(e, "id").(string); ok {
			has.targets[id] = true
		}
	}
	if c := checks.Targets; c != nil {
		fact, err := m.fact(ctx, c.Probe)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", checks.Path, c.Line, err)
		}
		v, err := c.value(ctx, fact, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", checks.Path, c.Line, err)
		}
		for _, e := range list(v) {
			if id, ok := e.(string); ok {
				has.targets[id] = true
			}
		}
	}
	return has, nil
}

// fit names every line of the checks that asks for what the app has not got.
func (c *Checks) fit(has *advertised) error {
	var errs []error
	said := map[string]bool{}
	fail := func(line int, format string, args ...any) {
		err := &ParseError{c.Path, line, fmt.Sprintf(format, args...)}
		if !said[err.Error()] {
			said[err.Error()] = true
			errs = append(errs, err)
		}
	}
	c.eachAction(func(_ string, it Item) {
		switch it.Verb {
		case "call":
			if !has.methods[it.Method] {
				fail(it.Line, "the app has no method %s", it.Method)
			}
		case "tap", "swipe", "drag":
			if !has.targets[it.Target] {
				fail(it.Line, "the app has no target %s that is on screen now, and `targets` does not name it", it.Target)
			}
		}
	})
	c.eachCheck(func(_ string, ck *Check) {
		if ck.Probe.Kind != "slice" {
			return
		}
		whole := &shape{kind: "object", fields: map[string]*shape{}}
		for _, n := range ck.Probe.Names {
			s := has.slices[n]
			if s == nil {
				fail(ck.Line, "the app has no state slice %s", n)
				s = anything
			}
			whole.fields[n] = s
		}
		if len(ck.Probe.Names) == 1 {
			whole = whole.fields[ck.Probe.Names[0]]
		}
		for _, miss := range ck.misses(whole) {
			fail(ck.Line, "%s: %s", ck.Probe, miss)
		}
	})
	return errors.Join(errs...)
}

// blind says why nothing shows that a step with no fault can fail; empty when
// something does. Nothing done to the app can spoil a file or a page, so a
// step that only reads those is tried on empty ones instead.
func (s *StepChecks) blind(ctx context.Context) string {
	for _, it := range s.Auto {
		c := it.Check
		if c == nil || c.Probe.Kind != "file" && c.Probe.Kind != "web" {
			return "has no fault: nothing shows that it can fail"
		}
		empties := []any{"", []any{}, map[string]any{}}
		if c.Probe.Kind == "web" {
			empties = []any{map[string]any{"status": 200, "text": ""}}
		}
		for _, e := range empties {
			if ok, err := c.eval(ctx, e, nil, nil); ok && err == nil {
				return fmt.Sprintf("PASSES ON NOTHING: %s is true of %s", c.Src, brief(e))
			}
		}
	}
	return ""
}

// Prove runs each automatic step of app's checklist as it is written, when
// it must pass, and with its fault in place, when it must not. A step that
// passes with its fault in place checks nothing. It opens no run and ticks
// nothing. only, when it is not empty, names the steps to prove. It works on
// a muted game, and puts it back as it found it however it ends: finished,
// stopped, or with the app gone.
func Prove(ctx context.Context, link Link, cfg Config, opt Options, app string, only []string, logf func(string, ...any)) (err error) {
	list, checks, err := readBoth(cfg, app)
	if err != nil {
		return err
	}
	if checks == nil {
		return fmt.Errorf("review: there is no %s", checksPath(list.Path))
	}
	g, m, err := reach(ctx, cfg, link, opt, app, checks.Path)
	if err != nil {
		return err
	}
	device := g.device(m.session.ID)
	if _, personal := g.personal(ctx, device); personal {
		return fmt.Errorf("review: %s is somebody's own device: prove breaks the app on purpose, and needs a lab phone", device)
	}
	// The device is proved on by one at a time, and never under a pass.
	release, free, err := g.freeSound(ctx, device)
	if err != nil {
		return err
	}
	if !free {
		return fmt.Errorf("review: %s: %w", device, errSoundHeld)
	}
	defer release()
	g = g.holding(device)
	m.verbs = g
	if err := m.front(ctx); err != nil {
		return err
	}
	heard := m.session.DialIn
	if v, err := m.call(ctx, "audio_status", nil); err == nil && field(v, "muted") == false {
		heard = true
	}
	if err := m.hush(ctx); err != nil {
		return fmt.Errorf("review: %w: %w", errUnmuted, err)
	}
	var bad []string
	note := func(id, format string, args ...any) {
		line := "r:" + id + " " + fmt.Sprintf(format, args...)
		bad = append(bad, line)
		logf("%s", line)
	}
	defer func() {
		// Somebody who pressed Ctrl-C is told what became of the phone.
		stopped := ctx.Err() != nil
		if stopped {
			logf("review: stopped; putting the app back")
		}
		if rerr := m.putBackAfter(ctx, checks, heard); rerr != nil {
			logf("restore: %v", rerr)
			err = errors.Join(err, fmt.Errorf("review: the app could not be put back: %w", rerr))
		} else if stopped {
			logf("review: the app is put back")
		}
	}()
	done := 0
	for _, s := range list.Steps {
		ck := checks.step(s.ID)
		if ck.Kind() != StepAuto || len(only) > 0 && !slices.Contains(only, s.ID) {
			continue
		}
		done++
		for _, fault := range []bool{false, true} {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if fault && len(ck.Fault) == 0 {
				if why := ck.blind(ctx); why != "" {
					note(s.ID, "%s", why)
				} else {
					logf("r:%s fails on an empty page and an empty file, as it must", s.ID)
				}
				continue
			}
			err := m.hush(ctx)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return fmt.Errorf("review: %w: %w", errUnmuted, err)
			}
			from := time.Now()
			out := m.run(ctx, ck, fault)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			took := time.Since(from).Round(10 * time.Millisecond)
			switch {
			case !fault && out.State != CheckMet:
				note(s.ID, "does not pass as it is written: %s in %s%s", out.State, took, out.told())
			case !fault:
				logf("r:%s passes, in %s", s.ID, took)
			case out.State == CheckMet:
				note(s.ID, "PASSES WITH ITS FAULT IN PLACE: it checks nothing")
			case out.State == CheckCannot:
				note(s.ID, "could not be tried with its fault, in %s%s", took, out.told())
			default:
				logf("r:%s fails with its fault, as it must (%s in %s%s)", s.ID, out.State, took, out.told())
			}
			if out.Gone {
				return fmt.Errorf("the app stopped in r:%s", s.ID)
			}
		}
	}
	logf("%s proved", plural(done, "step", "steps"))
	if len(bad) > 0 {
		return fmt.Errorf("%s not proved:\n%s", plural(len(bad), "thing", "things"), strings.Join(bad, "\n"))
	}
	return nil
}

// provePutBack bounds putting the app back after prove, an app that has to be
// started again included.
const provePutBack = 2 * time.Minute

// putBackAfter restores the app after prove, starting it again if it is gone:
// it is a lab phone that was left in a fault's state, not somebody's game
// that they closed.
func (m *machine) putBackAfter(ctx context.Context, checks *Checks, heard bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), provePutBack)
	defer cancel()
	if err := m.front(ctx); err != nil {
		if err := m.open(ctx, m.session.Bundle, m.session.ID); err != nil {
			return err
		}
	}
	return m.restore(ctx, checks, heard)
}
