// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// View is a run as it now stands, for a program to read.
type View struct {
	Run       int64  `json:"run"`
	App       string `json:"app"`
	Name      string `json:"name"`
	Checklist string `json:"checklist"`
	OpenedAt  int64  `json:"opened_at"`
	ClosedAt  int64  `json:"closed_at,omitempty"`
	// Problem is what keeps the run from being conducted, its checks from
	// being used or its ticks from being written; empty when nothing does.
	Problem string       `json:"problem,omitempty"`
	Devices []DeviceView `json:"devices"`
	Steps   []StepView   `json:"steps,omitempty"`
}

// The states of a device in a run.
const (
	StateIdle    = "idle"    // its pill waits for a tap
	StateMachine = "machine" // the machine has the app
	StateWalking = "walking" // the reviewer is on a step
	StateReport  = "report"  // it says what the machine found
	StateDone    = "done"    // past the last step
)

// DeviceView is one device's part of a run. A device with no part in it is
// not listed.
type DeviceView struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Connected bool   `json:"connected"`
	State     string `json:"state"`
	// Steps are the reviewer's own, and Left those nobody has passed.
	Steps   int `json:"steps"`
	Passed  int `json:"passed"`
	Skipped int `json:"skipped"`
	Left    int `json:"left"`
	// Pill is what the app's pill says; Step, Section and Text are where the
	// walk stands.
	Pill    string       `json:"pill,omitempty"`
	Step    string       `json:"step,omitempty"`
	Section string       `json:"section,omitempty"`
	Text    string       `json:"text,omitempty"`
	Machine *MachineView `json:"machine,omitempty"`
}

// MachineView is the machine's part on a device.
type MachineView struct {
	State    string `json:"state,omitempty"`
	Passed   int    `json:"passed"`
	Failed   int    `json:"failed"`
	Unjudged int    `json:"unjudged"`
	Left     int    `json:"left"`
	// Why says what ended a pass early, or what an armed one waits for.
	Why string `json:"why,omitempty"`
}

// StepView is one step, and what became of it on each device it names.
type StepView struct {
	ID      string            `json:"id"`
	Section string            `json:"section,omitempty"`
	Text    string            `json:"text"`
	On      map[string]StepOn `json:"on"`
}

type StepOn struct {
	Verdict string      `json:"verdict"`
	By      string      `json:"by,omitempty"`
	Build   string      `json:"build,omitempty"`
	Checks  []CheckView `json:"checks,omitempty"`
}

type CheckView struct {
	Said    string `json:"said"`
	State   string `json:"state"`
	Seen    string `json:"seen,omitempty"`
	Picture string `json:"picture,omitempty"`
}

// View is the run as it now stands; with steps, every step of it.
func (c *Conductor) View(steps bool) View {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := View{Run: c.run.ID, App: c.run.App, Name: c.appName(), Checklist: c.run.Checklist, OpenedAt: c.run.OpenedAt.Unix(), Problem: c.problem, Devices: []DeviceView{}}
	if c.run.Closed {
		v.ClosedAt = c.run.ClosedAt.Unix()
	}
	if c.checksProblem != "" {
		v.Problem = strings.TrimPrefix(v.Problem+"; checks not loaded: "+c.checksProblem, "; ")
	}
	for _, d := range c.cfg.Devices {
		if dv, ok := c.deviceView(d); ok {
			v.Devices = append(v.Devices, dv)
		}
	}
	if !steps {
		return v
	}
	for i := range c.list.Steps {
		s := &c.list.Steps[i]
		if s.ID == "" {
			continue
		}
		sv := StepView{ID: s.ID, Section: c.list.Sections[s.SectionLine].Title, Text: s.Speak(0, c.deviceNames()).Caption, On: map[string]StepOn{}}
		for _, d := range s.DevicesOf(c.first()) {
			f := c.facts[s.ID][d]
			on := StepOn{Verdict: f.Verdict, By: f.By, Build: f.Build}
			for _, r := range c.seen[s.ID][d] {
				on.Checks = append(on.Checks, CheckView{Said: r.Said, State: r.State, Seen: r.Seen, Picture: r.Picture})
			}
			sv.On[d] = on
		}
		v.Steps = append(v.Steps, sv)
	}
	return v
}

func (c *Conductor) deviceView(d Device) (DeviceView, bool) {
	p, began, _ := c.store.PlaceOf(c.run.ID, d.Name)
	stops := c.stops(d.Name, p)
	if c.noPart(d.Name, stops) {
		return DeviceView{}, false
	}
	v := DeviceView{Name: d.Name, Label: d.label(), Connected: c.connected[d.Name], State: StateIdle,
		Steps: total(stops), Passed: c.count(stops, d.Name, VerdictPassed), Skipped: c.count(stops, d.Name, VerdictSkipped), Left: c.left(d.Name)}
	switch {
	case c.passing(d.Name):
		v.State, v.Pill = StateMachine, c.passShow(d.Name).Pill
	case !began || !p.Walking:
		v.Pill = c.idlePill(d, stops, p, began)
	default:
		if i := index(stops, p); i >= 0 {
			// A copy of the place: reading must not count a heading as heard.
			at := p
			show := c.speak(d, stops, i, &at, false)
			v.State, v.Pill, v.Text = StateWalking, show.Pill, show.Caption
			switch stops[i].kind {
			case KindReport:
				v.State = StateReport
			case KindDone:
				v.State = StateDone
			default:
				v.Step = stops[i].step.ID
				v.Section = c.list.Sections[stops[i].step.SectionLine].Title
			}
		}
	}
	if len(c.automatic(d.Name)) > 0 {
		t, pass := c.tally(d.Name), c.passes[d.Name]
		m := &MachineView{State: pass.State, Passed: t.passed, Failed: t.failed, Unjudged: t.unjudged, Left: t.left, Why: pass.Why}
		if pass.State == PassArmed {
			m.Why = c.waits[d.Name]
		}
		v.Machine = m
	}
	return v, true
}

// ── reading ────────────────────────────────────────────────────────

// Feed is every open run as it now stands. N grows with every change; a
// reader gives it back, with Epoch, to be answered when something changes.
// It is state and not a list of what happened: a reader that was away for an
// hour misses nothing it needs.
type Feed struct {
	Epoch string `json:"epoch"`
	N     uint64 `json:"n"`
	Runs  []View `json:"runs"`
}

var errStopping = errors.New("review: the daemon is stopping")

// Watch answers with the open runs once they are not what the reader has: at
// once, or when something changes. When ctx ends it answers with what there
// is.
func (s *Service) Watch(ctx context.Context, epoch string, after uint64) (*Feed, error) {
	for {
		select {
		case <-s.ended:
			return nil, errStopping
		default:
		}
		s.feed.Lock()
		n, changed := s.n, s.changed
		s.feed.Unlock()
		if epoch != s.epoch || n != after {
			break
		}
		select {
		case <-changed:
			pause(ctx, changesTogether)
			continue
		case <-ctx.Done():
		case <-s.ended:
			return nil, errStopping
		}
		break
	}
	s.feed.Lock()
	f := &Feed{Epoch: s.epoch, N: s.n, Runs: []View{}}
	s.feed.Unlock()
	runs, err := s.store.OpenRuns()
	if err != nil {
		return nil, err
	}
	for i := range runs {
		f.Runs = append(f.Runs, s.view(&runs[i], false))
	}
	return f, nil
}

// view is a run for a reader, whatever state it is in: one that cannot be
// read says so.
func (s *Service) view(run *Run, steps bool) View {
	var v View
	c, err := s.inspect(run)
	if err != nil {
		v = View{Run: run.ID, App: run.App, Name: run.App, Checklist: run.Checklist, OpenedAt: run.OpenedAt.Unix(), Problem: err.Error(), Devices: []DeviceView{}}
	} else {
		v = c.View(steps)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.problems[run.ID]; p.why != "" && !run.Closed {
		v.Problem = "not being conducted: " + p.why
	}
	return v
}

// find is the run a caller means: by number, or app's newest.
func (s *Service) find(app string, id int64) (*Run, error) {
	run, err := (*Run)(nil), error(nil)
	if id != 0 {
		run, err = s.store.Run(id)
	} else {
		run, err = s.store.LastRun(app)
	}
	if err == nil && (run == nil || app != "" && run.App != app) {
		if id != 0 {
			return nil, fmt.Errorf("review: there is no run %d", id)
		}
		return nil, noRun(app)
	}
	return run, err
}

// Read is one run, open or closed, with every step of it.
func (s *Service) Read(app string, id int64) (*View, error) {
	run, err := s.find(app, id)
	if err != nil {
		return nil, err
	}
	v := s.view(run, true)
	return &v, nil
}

// ── a seat's buttons ───────────────────────────────────────────────

// ErrNext refuses to pass a step from anywhere but the device.
var ErrNext = errors.New("a step is passed by its reviewer, with the pill's own next: back, repeat, skip and end can be pressed from here")

// Press presses a button of a device's pill, as if on the device. id is the
// caller's own for this press: the same one twice is one press. "next" is
// refused: it says that somebody saw the step pass.
func (s *Service) Press(app string, id int64, device, button, press string) (string, error) {
	switch button {
	case "back", "repeat", "skip", "end":
	case "next":
		return "", ErrNext
	default:
		return "", fmt.Errorf("review: no such button: %s", quoted(button))
	}
	if press == "" {
		return "", errors.New("review: a press needs an id of its caller's choosing, so that one sent twice is pressed once")
	}
	run, err := s.find(app, id)
	if err != nil {
		return "", err
	}
	if run.Closed {
		return "", fmt.Errorf("review: run %d is closed", run.ID)
	}
	c, err := s.conductorOf(run)
	if err != nil {
		return "", err
	}
	device = strings.ToLower(device)
	if _, ok := c.device(device); !ok {
		return "", fmt.Errorf("review: run %d has no device %s", run.ID, quoted(device))
	}
	fresh, err := s.store.Pressed(run.ID, press, device, button, time.Now())
	if err != nil {
		return "", err
	}
	if fresh {
		c.press(device, button)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	d, _ := c.device(device)
	v, _ := c.deviceView(d)
	return strings.TrimSpace(v.Pill + "\n" + v.Text), nil
}

// press moves a device's walk, and leaves what it is to show for the app's
// own loop. A device whose app is not there shows it when it is: it is read
// from the rows then.
func (c *Conductor) press(device, button string) {
	c.mu.Lock()
	walking := false
	if p, _, err := c.store.PlaceOf(c.run.ID, device); err == nil {
		walking = p.Walking
	}
	busy := c.passing(device)
	c.mu.Unlock()
	if !walking && !busy {
		return // there is no walk to move, and a press does not begin one
	}
	show := c.Tap(device, button)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pressed == nil {
		c.pressed = map[string]Show{}
	}
	c.pressed[device] = show
}

// takePressed is what a press left for a device to show.
func (c *Conductor) takePressed(device string) (Show, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	show, ok := c.pressed[device]
	delete(c.pressed, device)
	return show, ok
}

// Look reads one state slice of the app under review on a device, or with no
// slice takes a picture of the app. What the app says is its own words.
func (s *Service) Look(ctx context.Context, app string, id int64, device, slice string) (any, error) {
	run, err := s.find(app, id)
	if err != nil {
		return nil, err
	}
	if run.Closed {
		return nil, fmt.Errorf("review: run %d is closed", run.ID)
	}
	c, err := s.conductorOf(run)
	if err != nil {
		return nil, err
	}
	g := c.guarded(s.args.Link)
	found, err := g.Sessions(ctx, run.App)
	if err != nil {
		return nil, err
	}
	for _, f := range found {
		if d := g.device(f.ID); d == "" || d != strings.ToLower(device) && device != "" {
			continue
		}
		if slice != "" {
			return g.Ask(ctx, "app_state", map[string]any{"session_id": f.ID, "slice": slice}, readWait)
		}
		return g.Ask(ctx, "app_screenshot", map[string]any{"session_id": f.ID}, callWait)
	}
	return nil, errors.New("the app is not connected on that device")
}
