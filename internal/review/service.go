// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

// ConfigFile is the reviewer's configuration, in the review directory: which
// of their devices plays which part of a checklist, and where the checklists
// are. Spyder has no devices and no apps of its own to put there.
const ConfigFile = "review.json"

// How often the service looks for runs to conduct, and how soon a run that
// could not be conducted is tried again.
const (
	runsEvery  = time.Second
	retryAfter = 5 * time.Second
	// stopWait bounds waiting for a conductor to let go, which may be
	// putting an app back.
	stopWait = putBackWait + 10*time.Second
	// changesTogether is how long after a change a reader of the feed is
	// answered: one tap changes several rows.
	changesTogether = 50 * time.Millisecond
)

// ServiceArgs are what a Service needs.
type ServiceArgs struct {
	// Dir holds the rows, the locks, the pictures and review.json.
	Dir string
	// Link is how it reaches apps and devices.
	Link Link
	// Conduct: this daemon conducts the open runs. One that shares its data
	// directory with the daemon that does only reads and writes rows.
	Conduct bool
	Logf    func(format string, args ...any)
	// Event is told when a run starts, needs its reviewer, or is closed.
	Event func(name string, data map[string]string)
}

// Service is the daemon's side of review mode: it conducts every open run
// from the moment it starts, and answers the review verbs.
type Service struct {
	args  ServiceArgs
	store *Store

	// changing is held while a run is opened or closed, so that the loop
	// does not take up a run that is half made.
	changing sync.Mutex

	mu       sync.Mutex
	live     map[int64]*conducting
	problems map[int64]problem
	open     map[int64]string // the app to open on the first device, once

	// The feed: a number that grows with every change, and a channel closed
	// at the next one. epoch tells this daemon's numbers from another's.
	feed    sync.Mutex
	epoch   string
	n       uint64
	changed chan struct{}
	ended   chan struct{} // closed when Run returns; readers wait no longer
}

type conducting struct {
	c      *Conductor
	cancel context.CancelFunc
	done   chan struct{}
}

type problem struct {
	why   string
	retry time.Time
}

// OpenService opens the review directory. Run conducts.
func OpenService(a *ServiceArgs) (*Service, error) {
	store, err := OpenStore(filepath.Join(a.Dir, "review.db"))
	if err != nil {
		return nil, err
	}
	s := &Service{args: *a, store: store, live: map[int64]*conducting{}, problems: map[int64]problem{}, open: map[int64]string{},
		epoch: rand.Text(), n: 1, changed: make(chan struct{}), ended: make(chan struct{})}
	if s.args.Logf == nil {
		s.args.Logf = func(string, ...any) {}
	}
	if s.args.Event == nil {
		s.args.Event = func(string, map[string]string) {}
	}
	store.wrote = s.bump
	return s, nil
}

// Close closes the rows. Run must have returned.
func (s *Service) Close() error { return s.store.Close() }

func (s *Service) bump() {
	s.feed.Lock()
	defer s.feed.Unlock()
	s.n++
	close(s.changed)
	s.changed = make(chan struct{})
}

// Run conducts every open run until ctx ends, and then lets go of the
// devices. It is called once.
func (s *Service) Run(ctx context.Context) {
	defer close(s.ended)
	if !s.args.Conduct {
		<-ctx.Done()
		return
	}
	defer func() {
		s.mu.Lock()
		all := make([]*conducting, 0, len(s.live))
		for _, l := range s.live {
			all = append(all, l)
		}
		s.mu.Unlock()
		for _, l := range all {
			l.cancel()
		}
		for _, l := range all {
			<-l.done
		}
	}()
	for {
		s.tend(ctx)
		if pause(ctx, runsEvery) != nil {
			return
		}
	}
}

// tend takes up each open run nobody conducts, and drops each that was closed.
func (s *Service) tend(ctx context.Context) {
	s.changing.Lock()
	defer s.changing.Unlock()
	runs, err := s.store.OpenRuns()
	if err != nil {
		s.args.Logf("review: the open runs cannot be read: %v", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, l := range s.live {
		if !slices.ContainsFunc(runs, func(r Run) bool { return r.ID == id }) {
			l.cancel()
		}
	}
	for _, r := range runs {
		if s.live[r.ID] != nil || time.Now().Before(s.problems[r.ID].retry) || ctx.Err() != nil {
			continue
		}
		rctx, cancel := context.WithCancel(ctx)
		l := &conducting{cancel: cancel, done: make(chan struct{})}
		s.live[r.ID] = l
		go s.conduct(rctx, r, l)
	}
}

// conduct conducts one run until ctx ends or it cannot. A fault in it is its
// own: it is logged with where it was, said in the run's status, and the run
// is taken up again; the daemon and the other runs go on.
func (s *Service) conduct(ctx context.Context, r Run, l *conducting) {
	defer close(l.done)
	defer l.cancel()
	err := s.conductOnce(ctx, r, l)
	s.mu.Lock()
	delete(s.live, r.ID)
	was := s.problems[r.ID].why
	if err != nil && ctx.Err() == nil {
		s.problems[r.ID] = problem{err.Error(), time.Now().Add(retryAfter)}
	}
	s.mu.Unlock()
	if err != nil && ctx.Err() == nil && err.Error() != was {
		s.args.Logf("review: run %d of %s is not being conducted: %v", r.ID, r.App, err)
		s.bump()
	}
}

func (s *Service) conductOnce(ctx context.Context, r Run, l *conducting) (err error) {
	defer func() {
		if p := recover(); p != nil {
			s.args.Logf("review: a fault in run %d: %v\n%s", r.ID, p, debug.Stack())
			err = fmt.Errorf("review: a fault in the conductor: %v", p)
		}
	}()
	cfg, err := s.config(r.Options.Devices)
	if err != nil {
		return err
	}
	c, err := Resume(s.store, cfg, r.App, time.Now, s.args.Logf)
	if err != nil {
		return err
	}
	defer c.Release() // a no-op once Conduct has run
	c.needs = func(device, why string) {
		s.args.Event("review.waiting", map[string]string{"run": fmt.Sprint(r.ID), "bundle_id": r.App, "device": device, "why": why})
	}
	s.mu.Lock()
	l.c = c
	c.opt.Open = s.open[r.ID]
	delete(s.open, r.ID)
	had := s.problems[r.ID].why != ""
	delete(s.problems, r.ID)
	s.mu.Unlock()
	if had {
		s.args.Logf("review: run %d of %s is conducted again", r.ID, r.App)
	}
	s.bump()
	return c.Conduct(ctx, s.args.Link)
}

// ── the configuration ──────────────────────────────────────────────

// config is review.json with a run's stand-ins over it.
func (s *Service) config(standIns map[string]string) (Config, error) {
	path := filepath.Join(s.args.Dir, ConfigFile)
	var cfg Config
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		d := json.NewDecoder(strings.NewReader(string(raw)))
		d.DisallowUnknownFields()
		if err := d.Decode(&cfg); err != nil {
			return cfg, fmt.Errorf("review: %s: %w", path, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return cfg, fmt.Errorf("review: %w", err)
	}
	seen := map[string]bool{}
	for i := range cfg.Devices {
		d := &cfg.Devices[i]
		if d.Name = strings.ToLower(strings.TrimSpace(d.Name)); d.Name == "" || seen[d.Name] {
			return cfg, fmt.Errorf("review: %s: each device needs a name of its own, the word its checklists use", path)
		}
		seen[d.Name] = true
	}
	for app, p := range cfg.Checklists {
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			if home, err := os.UserHomeDir(); err == nil {
				cfg.Checklists[app] = filepath.Join(home, rest)
			}
		}
	}
	if cfg.Checklists == nil {
		cfg.Checklists = map[string]string{}
	}
	words := map[string]bool{}
	for w := range standIns {
		if w = strings.ToLower(w); words[w] {
			return cfg, fmt.Errorf("review: the devices name %q twice", w)
		}
		words[w] = true
	}
	cfg = cfg.standIn(standIns)
	for _, d := range cfg.Devices {
		if !deviceWord.MatchString(d.Name) {
			return cfg, fmt.Errorf("review: %q cannot be a checklist's word for a device: use letters, digits, - and _", d.Name)
		}
	}
	return cfg, nil
}

// deviceWord is a checklist's word for a device. It is also the name of the
// folder its pictures go in.
var deviceWord = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// plays is Options.Plays.
func (s *Service) plays(run *Run, word string) string {
	cfg, err := s.config(run.Options.Devices)
	if err != nil {
		return ""
	}
	for _, d := range cfg.Devices {
		if d.Name == word {
			return d.Spyder
		}
	}
	return ""
}

// standIn is the configuration with other devices in place of the configured
// ones. With any given, a run reaches those and no others: the rest keep
// their names, which the checklist uses, and have no address.
func (cfg Config) standIn(devices map[string]string) Config {
	if len(devices) == 0 {
		return cfg
	}
	cfg.Devices = slices.Clone(cfg.Devices)
	for i := range cfg.Devices {
		cfg.Devices[i].Spyder = ""
	}
	names := make([]string, 0, len(devices))
	for n := range devices {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		word := strings.ToLower(n)
		i := slices.IndexFunc(cfg.Devices, func(d Device) bool { return d.Name == word })
		if i < 0 {
			i = len(cfg.Devices)
			cfg.Devices = append(cfg.Devices, Device{Name: word})
		}
		cfg.Devices[i].Spyder = devices[n]
	}
	return cfg
}

func (s *Service) configFor(app, checklist string, standIns map[string]string) (Config, error) {
	cfg, err := s.config(standIns)
	if err != nil {
		return cfg, err
	}
	if checklist != "" {
		if !filepath.IsAbs(checklist) {
			return cfg, fmt.Errorf("review: the checklist must be an absolute path: %s", checklist)
		}
		cfg.Checklists = map[string]string{app: checklist}
	}
	where := filepath.Join(s.args.Dir, ConfigFile)
	if cfg.Checklists[app] == "" {
		return cfg, fmt.Errorf("review: no checklist is configured for %s: name one, or put it under \"checklists\" in %s", app, where)
	}
	if len(cfg.Devices) == 0 {
		return cfg, fmt.Errorf("review: no devices are configured: name one, or list the review's devices in %s", where)
	}
	return cfg, nil
}

// ── the verbs ──────────────────────────────────────────────────────

// StartArgs are how a run is opened.
type StartArgs struct {
	App       string
	Checklist string            // in place of the configured one
	Devices   map[string]string // stand-ins; see RunOptions
	Fresh     bool              // clear every box first
	Begin     bool              // arm the machine pass
	Quiet     bool
	Owner     string
	Open      string // an app to open on the first device
}

// Start opens a run. The daemon conducts it from here on.
func (s *Service) Start(a *StartArgs) (string, error) {
	cfg, err := s.configFor(a.App, a.Checklist, a.Devices)
	if err != nil {
		return "", err
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	c, added, err := Start(s.store, cfg, StartOptions{App: a.App, Fresh: a.Fresh,
		Run: RunOptions{Quiet: a.Quiet, Owner: a.Owner, Devices: a.Devices}}, time.Now, s.args.Logf)
	if err != nil {
		return "", err
	}
	run := c.Run()
	var b strings.Builder
	fmt.Fprintf(&b, "run %d of %s opened on %s\n", run.ID, run.App, run.Checklist)
	if added > 0 {
		fmt.Fprintf(&b, "%s had no id; ids were added to the checklist\n", plural(added, "step", "steps"))
	}
	if a.Begin {
		b.WriteString(c.armed())
	}
	if a.Open != "" {
		s.mu.Lock()
		s.open[run.ID] = a.Open
		s.mu.Unlock()
	}
	if !s.args.Conduct {
		b.WriteString("this daemon does not conduct: the one that writes this data directory does\n")
	}
	b.WriteString(c.Status())
	s.args.Event("review.started", map[string]string{"run": fmt.Sprint(run.ID), "bundle_id": run.App})
	return b.String(), nil
}

func (c *Conductor) armed() string {
	switch steps, again := c.Arm(); {
	case steps > 0:
		return fmt.Sprintf("the machine pass begins by itself when the app connects: %s. On somebody's own device it waits until the device is left alone\n", plural(steps, "step", "steps"))
	case again > 0:
		return fmt.Sprintf("the %s the machine did are done again if the app is another build\n", plural(again, "step", "steps"))
	}
	return "the machine has no steps to do\n"
}

// conductor is the one conducting app's open run, or why there is none.
func (s *Service) conductor(app string) (*Conductor, error) {
	run, err := s.store.OpenRun(app)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, noRun(app)
	}
	return s.conductorOf(run)
}

func (s *Service) conductorOf(run *Run) (*Conductor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.live[run.ID]; l != nil && l.c != nil {
		return l.c, nil
	}
	if p := s.problems[run.ID]; p.why != "" {
		return nil, fmt.Errorf("run %d of %s is not being conducted: %s", run.ID, run.App, p.why)
	}
	return nil, fmt.Errorf("run %d of %s is not being conducted by this daemon yet", run.ID, run.App)
}

func noRun(app string) error {
	return fmt.Errorf("review: %s has no open run; start one with `spyder review start %s`", app, app)
}

// Begin arms the machine pass of app's open run.
func (s *Service) Begin(app string) (string, error) {
	c, err := s.conductor(app)
	if err != nil {
		return "", err
	}
	return c.armed(), nil
}

// CloseRun closes app's open run, once whatever a pass changed on a device
// has been put back. Its rows stay.
func (s *Service) CloseRun(app string) (string, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	run, err := s.store.OpenRun(app)
	if err != nil {
		return "", err
	}
	if run == nil {
		return "", noRun(app)
	}
	last := ""
	if c, err := s.inspect(run); err == nil {
		last = c.Status()
	}
	s.mu.Lock()
	l := s.live[run.ID]
	s.mu.Unlock()
	if l != nil {
		l.cancel()
		select {
		case <-l.done:
		case <-time.After(stopWait):
			return "", fmt.Errorf("review: run %d stays open: its conductor has not let go of the device", run.ID)
		}
		if l.c != nil {
			l.c.farewell(s.args.Link)
		}
	}
	if err := s.store.CloseRun(run.ID, time.Now()); err != nil {
		return "", err
	}
	s.args.Event("review.completed", map[string]string{"run": fmt.Sprint(run.ID), "bundle_id": run.App})
	return fmt.Sprintf("run %d of %s closed\n%s", run.ID, app, last), nil
}

// inspect is the run as a reader sees it, whoever conducts it.
func (s *Service) inspect(run *Run) (*Conductor, error) {
	s.mu.Lock()
	l := s.live[run.ID]
	var c *Conductor
	if l != nil {
		c = l.c
	}
	s.mu.Unlock()
	if c != nil {
		return c, nil
	}
	cfg, err := s.config(run.Options.Devices)
	if err != nil {
		return nil, err
	}
	return InspectRun(s.store, cfg, run, time.Now, func(string, ...any) {})
}

// Status is app's open run in a few lines, and what stands between it and a
// pill on a device.
func (s *Service) Status(ctx context.Context, app string) (string, error) {
	if app == "" {
		return s.statuses(ctx)
	}
	run, err := s.store.OpenRun(app)
	if err != nil {
		return "", err
	}
	if run == nil {
		return "", noRun(app)
	}
	var b strings.Builder
	if _, err := s.conductorOf(run); err != nil {
		fmt.Fprintf(&b, "NOT CONDUCTED: %v\n", err)
	}
	c, err := s.inspect(run)
	if err != nil {
		if b.Len() > 0 {
			return b.String(), nil
		}
		return "", err
	}
	b.WriteString(c.Status())
	b.WriteString(c.Reach(ctx, s.args.Link))
	return b.String(), nil
}

// statuses is every open run's.
func (s *Service) statuses(ctx context.Context) (string, error) {
	runs, err := s.store.OpenRuns()
	if err != nil {
		return "", err
	}
	if len(runs) == 0 {
		return "no review is open\n", nil
	}
	var all []string
	for _, r := range runs {
		one, err := s.Status(ctx, r.App)
		if err != nil {
			one = fmt.Sprintf("run %d of %s: %v\n", r.ID, r.App, err)
		}
		all = append(all, one)
	}
	return strings.Join(all, "\n"), nil
}

// Check reads app's checklist and checks as a run would, adds the ids it
// lacks, counts the steps, and holds the checks against the app if it is
// connected.
func (s *Service) Check(ctx context.Context, app, checklist string, standIns map[string]string) (string, error) {
	cfg, err := s.configFor(app, checklist, standIns)
	if err != nil {
		return "", err
	}
	report, err := CheckList(cfg, app)
	if err != nil {
		return "", err
	}
	kinds, err := CountKinds(cfg, app)
	if err != nil {
		return "", err
	}
	report += kinds
	held, err := CheckApp(ctx, s.args.Link, cfg, Options{Facts: s.store, Plays: s.plays}, app)
	if errors.Is(err, ErrNotConnected) {
		return report + fmt.Sprintf("NOT HELD AGAINST THE APP: %v. A misspelt method, slice, path or target would not be seen\n", err), nil
	}
	if err != nil {
		return "", err
	}
	return report + held, nil
}

// ProveArgs are what to prove, and where.
type ProveArgs struct {
	App       string
	Checklist string
	// Device is the checklist's word, and Spyder the lab phone that plays it:
	// named each time, since prove breaks the app on purpose.
	Device, Spyder string
	Only           []string
	Owner          string
}

// Prove runs each automatic step twice on a lab phone, once with its fault in
// place, and says what it found. It ends when ctx does, with the app put back.
func (s *Service) Prove(ctx context.Context, a *ProveArgs) (string, error) {
	if a.Device == "" || a.Spyder == "" {
		return "", errors.New("review: prove needs the lab phone to work on: a device, as NAME=SPYDER")
	}
	cfg, err := s.configFor(a.App, a.Checklist, map[string]string{a.Device: a.Spyder})
	if err != nil {
		return "", err
	}
	// The one device, under the checklist's own first word if need be.
	i := slices.IndexFunc(cfg.Devices, func(d Device) bool { return d.Spyder != "" })
	cfg.Devices = cfg.Devices[i : i+1]
	var mu sync.Mutex
	var b strings.Builder
	err = Prove(ctx, s.args.Link, cfg, Options{Facts: s.store, Plays: s.plays, Owner: a.Owner}, a.App, a.Only, func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&b, format+"\n", args...)
		s.args.Logf(format, args...)
	})
	mu.Lock()
	defer mu.Unlock()
	return b.String(), err
}
