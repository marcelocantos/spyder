// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/itchyny/gojq"
	"gopkg.in/yaml.v3"
)

// The checks file: what a machine can see of a checklist's steps, beside the
// checklist and keyed by step id (docs/review.md).
// Both of its vocabularies, of probes and of actions, are closed, and nothing
// in it is a shell command.

// Checks is a parsed checks file.
type Checks struct {
	Path string
	// App is the app the checks are written for, by its store id.
	App string
	// Build is what names the build the app is, so that a verdict is good
	// for the build it was seen on. Nil when the file does not say.
	Build *Check
	// Targets lists the targets that are only sometimes on screen (the rows
	// of the sheets), from wherever the app's repository keeps them, so that
	// a misspelt one is found without opening every sheet.
	Targets *Check
	// Restore is done when a machine pass ends, however it ends.
	Restore []Item
	Steps   map[string]*StepChecks
}

// StepChecks is what the file says of one step. It has one of three shapes:
// automatic (Auto), a restatement of other steps (Needs), or watched while
// the reviewer does it (Given, Expect, Always, AtNext, Ask).
type StepChecks struct {
	ID   string
	Line int

	Arrange []Item // sets the scene; not under test
	Fault   []Item // after Arrange, must make Auto fail (spyder review prove)
	Auto    []Item

	Needs []string

	Given, Expect, Always, AtNext []*Check
	Ask                           string

	// Waits says what is missing before the step can be automatic. The step
	// is the reviewer's until then.
	Waits string
}

// Item is one line of a script: an action, or a check.
type Item struct {
	Line   int
	Verb   string
	Method string         // call
	Params map[string]any // call
	Target string         // tap, swipe, drag
	Dir    string         // swipe, drag
	Key    string         // key
	For    time.Duration  // wait, background
	Repeat int
	Check  *Check // given, expect, holds
}

// Check is one fact to look at: `WHERE | FILTER`.
type Check struct {
	Line   int
	Verb   string
	Src    string
	Probe  Probe
	Within time.Duration
	Say    string // what it expects, in words
	Show   *Check // what to give as seen
	query  *gojq.Query
	code   *gojq.Code
	usesW  bool // $was
}

// Probe is a WHERE. Kind is one of the closed list below.
type Probe struct {
	Kind string // slice, device, file, web
	// Names are the slices read (one, or several: the fact is then an
	// object by slice name); for a device probe, its question.
	Names []string
	Arg   string // an app id, a path, a URL
}

func (p Probe) String() string {
	switch p.Kind {
	case "slice":
		return strings.Join(p.Names, ", ")
	case "device":
		return strings.TrimSpace("device " + p.Names[0] + " " + p.Arg)
	}
	return p.Kind + " " + p.Arg
}

// The kinds of step.
const (
	StepAuto    = "automatic"
	StepNeeds   = "restatement"
	StepAct     = "you act, the machine judges"
	StepJudge   = "the machine checks the facts, you judge"
	StepHuman   = "human-only"
	StepWaiting = "waiting on an addition"
)

// Kind says which kind of step this is. A step with nothing written for it
// is human-only.
func (s *StepChecks) Kind() string {
	switch {
	case s == nil:
		return StepHuman
	case s.Waits != "":
		return StepWaiting
	case len(s.Auto) > 0:
		return StepAuto
	case len(s.Needs) > 0:
		return StepNeeds
	case s.Ask != "":
		return StepJudge
	}
	return StepAct
}

// slowFrom is how much waiting a script asks for before its step goes to the
// end of the machine pass, so that a broken build says so in the first minute.
const slowFrom = 10 * time.Second

// waits is how long the step's own script asks to wait.
func (s *StepChecks) waits() time.Duration {
	var d time.Duration
	for _, items := range [][]Item{s.Arrange, s.Auto} {
		for _, it := range items {
			d += it.For * time.Duration(max(it.Repeat, 1))
		}
	}
	return d
}

// How long a check may wait for its fact when it does not say. An expect
// follows an action and gives it time to happen. A holds or a given is about
// what is there already, and allows only for the app to draw it.
const (
	expectWithin = 5 * time.Second
	holdsWithin  = time.Second
	longestWait  = 10 * time.Minute
)

var (
	sliceRE  = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	targetRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	appIDRE  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z0-9_-]+)+$`)
)

var deviceProbes = map[string]bool{"state": true, "running": true, "posture": true, "ui": true, "alert": true, "app": true}
var directions = map[string]bool{"left": true, "right": true, "up": true, "down": true}
var actionVerbs = map[string]bool{"call": true, "tap": true, "swipe": true, "drag": true, "key": true, "relaunch": true, "background": true, "wait": true, "mark": true}
var checkVerbs = map[string]bool{"given": true, "expect": true, "holds": true}

// checksPath is where a checklist's checks are: beside it, by its name.
func checksPath(checklist string) string {
	return strings.TrimSuffix(checklist, filepath.Ext(checklist)) + ".checks.yaml"
}

// ReadChecks reads the checks file at path. A file that is not there is no
// checks, and no error.
func ReadChecks(path string) (*Checks, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseChecks(path, raw)
}

// ParseChecks parses a checks file. Every fault it finds is reported, each
// with its line.
func ParseChecks(path string, raw []byte) (*Checks, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	p := &checksParser{path: path}
	c := &Checks{Path: path, Steps: map[string]*StepChecks{}}
	if len(doc.Content) != 1 {
		return nil, fmt.Errorf("%s: empty", path)
	}
	p.fields(doc.Content[0], func(k string, key, v *yaml.Node) {
		switch k {
		case "app":
			c.App = p.str(v)
		case "build":
			c.Build = p.check(v, v.Line, "build")
		case "targets":
			c.Targets = p.check(v, v.Line, "targets")
		case "restore":
			c.Restore = p.items(k, v, false)
		case "steps":
			p.fields(v, func(id string, key, v *yaml.Node) {
				if !idRE.MatchString("r:" + id) {
					p.fail(key, "%q is not a step id", id)
					return
				}
				c.Steps[id] = p.step(id, key.Line, v)
			})
		case "scenes":
			// Somewhere to write a set-up that several steps share, for a
			// YAML anchor (&name) to name. Read where it is used, and here
			// too, so that a fault in it is found once it is written.
			p.fields(v, func(k string, _, v *yaml.Node) { p.items(k, v, false) })
		default:
			p.fail(key, "%q is not one of app, build, targets, restore, scenes, steps", k)
		}
	})
	return c, errors.Join(p.errs...)
}

type checksParser struct {
	path string
	errs []error
	seen map[string]bool
}

func (p *checksParser) fail(n *yaml.Node, format string, args ...any) {
	p.failAt(n.Line, format, args...)
}

func (p *checksParser) failAt(line int, format string, args ...any) {
	err := &ParseError{p.path, line, fmt.Sprintf(format, args...)}
	if p.seen == nil {
		p.seen = map[string]bool{}
	}
	// A shared set-up is read at each use: its fault is said once.
	if !p.seen[err.Error()] {
		p.seen[err.Error()] = true
		p.errs = append(p.errs, err)
	}
}

func deref(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// fields visits a mapping's fields in order. A repeated key is a fault: the
// YAML reader would keep one of the two and say nothing.
func (p *checksParser) fields(n *yaml.Node, visit func(k string, key, v *yaml.Node)) {
	n = deref(n)
	if n.Kind != yaml.MappingNode {
		p.fail(n, "a mapping is wanted here")
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if seen[k.Value] {
			p.fail(k, "%q is given twice", k.Value)
			continue
		}
		seen[k.Value] = true
		visit(k.Value, k, deref(n.Content[i+1]))
	}
}

func (p *checksParser) str(n *yaml.Node) string {
	if n.Kind != yaml.ScalarNode || strings.TrimSpace(n.Value) == "" {
		p.fail(n, "words are wanted here")
		return ""
	}
	return strings.TrimSpace(n.Value)
}

func (p *checksParser) duration(n *yaml.Node) time.Duration {
	d, err := time.ParseDuration(n.Value)
	if err != nil || d <= 0 || d > longestWait {
		p.fail(n, "%q is not a time such as 5s or 1m, up to %s", n.Value, longestWait)
	}
	return d
}

func (p *checksParser) step(id string, line int, n *yaml.Node) *StepChecks {
	s := &StepChecks{ID: id, Line: line}
	watched := false
	p.fields(n, func(k string, key, v *yaml.Node) {
		switch k {
		case "arrange":
			s.Arrange = p.items(k, v, false)
		case "fault":
			s.Fault = p.items(k, v, false)
		case "auto":
			s.Auto = p.items(k, v, true)
			p.script(s.Auto)
		case "needs":
			for _, e := range p.list(k, v) {
				s.Needs = append(s.Needs, p.str(e))
			}
		case "given", "expect", "always", "at-next":
			watched = true
			var out []*Check
			for _, e := range p.list(k, v) {
				out = append(out, p.check(e, e.Line, k))
			}
			switch k {
			case "given":
				s.Given = out
			case "expect":
				s.Expect = out
			case "always":
				s.Always = out
			case "at-next":
				s.AtNext = out
			}
		case "ask":
			watched = true
			s.Ask = p.str(v)
		case "waits":
			s.Waits = p.str(v)
		default:
			p.fail(key, "%q is not something a step can say", k)
		}
	})
	shapes := 0
	for _, has := range []bool{s.Auto != nil, s.Needs != nil, watched} {
		if has {
			shapes++
		}
	}
	switch {
	case shapes > 1:
		p.failAt(line, "%s mixes auto, needs and a watched step: it has one of the three", id)
	case shapes == 0 && s.Waits == "":
		p.failAt(line, "%s says nothing to check", id)
	case s.Auto == nil && s.Fault != nil:
		p.failAt(line, "%s has a fault and no auto to make fail", id)
	}
	return s
}

// list is what stands under key: one thing, or several. An empty list is
// somebody meaning to say something and not saying it.
func (p *checksParser) list(key string, n *yaml.Node) []*yaml.Node {
	if n = deref(n); n.Kind == yaml.SequenceNode {
		if len(n.Content) == 0 {
			p.fail(n, "%s has nothing in it", key)
		}
		var out []*yaml.Node
		for _, e := range n.Content {
			out = append(out, deref(e))
		}
		return out
	}
	return []*yaml.Node{n}
}

func (p *checksParser) items(key string, n *yaml.Node, checks bool) []Item {
	out := []Item{}
	for _, e := range p.list(key, n) {
		out = append(out, p.item(e, checks))
	}
	return out
}

func (p *checksParser) item(n *yaml.Node, checks bool) Item {
	it := Item{Line: n.Line, Repeat: 1}
	if n.Kind == yaml.ScalarNode {
		if n.Value != "mark" && n.Value != "relaunch" {
			p.fail(n, "%q is not an action that stands alone (mark and relaunch are)", n.Value)
		}
		it.Verb = n.Value
		return it
	}
	var with, repeat, value *yaml.Node
	mods := map[string]*yaml.Node{}
	p.fields(n, func(k string, key, v *yaml.Node) {
		switch {
		case actionVerbs[k] || checkVerbs[k]:
			if it.Verb != "" {
				p.fail(key, "%s and %s are two lines", it.Verb, k)
				return
			}
			it.Verb, value = k, v
		case k == "with":
			with = v
		case k == "repeat":
			repeat = v
		case k == "within" || k == "say" || k == "show":
			mods[k] = v
		default:
			p.fail(key, "%q is not an action or a check", k)
		}
	})
	if it.Verb == "" {
		p.fail(n, "nothing to do here")
		return it
	}
	if checkVerbs[it.Verb] {
		if !checks {
			p.fail(n, "%s is for a script (auto): this only sets things up", it.Verb)
		}
		if with != nil || repeat != nil {
			p.fail(n, "with and repeat are for actions")
		}
		it.Check = p.checkWith(value, n.Line, it.Verb, mods)
		return it
	}
	for k, v := range mods {
		p.fail(v, "%s is for a check", k)
	}
	if with != nil && it.Verb != "call" {
		p.fail(with, "with is for call")
	}
	if repeat != nil {
		if err := repeat.Decode(&it.Repeat); err != nil || it.Repeat < 1 || it.Repeat > 1000 {
			p.fail(repeat, "repeat is a number from 1 to 1000")
		}
	}
	switch it.Verb {
	case "call":
		it.Method = p.str(value)
		if it.Method == "audio_set_muted" || it.Method == "review_step" {
			p.fail(value, "%s is the review's: it has the app's sound, and a script does not touch it", it.Method)
		}
		it.Params = map[string]any{}
		if with != nil {
			if err := with.Decode(&it.Params); err != nil {
				p.fail(with, "with is a mapping: %v", err)
			}
		}
	case "tap", "swipe", "drag":
		it.Target = p.str(value)
		if it.Verb != "tap" {
			it.Target, it.Dir, _ = strings.Cut(it.Target, ":")
			if !directions[it.Dir] {
				p.fail(value, "%s is TARGET:left, right, up or down", it.Verb)
			}
		}
		if !targetRE.MatchString(it.Target) {
			p.fail(value, "%q is not a target", it.Target)
		}
	case "key":
		if it.Key = p.str(value); it.Key != "back" {
			p.fail(value, "the only key is back")
		}
	case "wait", "background":
		it.For = p.duration(value)
	default:
		p.fail(value, "%s stands alone", it.Verb)
	}
	return it
}

// moves says an item is an action that something can follow from: an expect
// is looked at before the last of these, and must not be true yet.
func (it Item) moves() bool {
	return it.Check == nil && it.Verb != "wait" && it.Verb != "mark"
}

// script holds a script to what makes it worth running.
func (p *checksParser) script(items []Item) {
	moved, checked := false, false
	for _, it := range items {
		moved = moved || it.moves()
		if it.Check == nil {
			continue
		}
		if it.Verb == "expect" && !moved {
			p.failAt(it.Line, "an expect follows from an action, and there is none before it: a fact that is only there to be read is holds")
		}
		checked = checked || it.Verb != "given"
	}
	if !checked && len(items) > 0 {
		p.failAt(items[0].Line, "this script checks nothing")
	}
}

func (p *checksParser) check(n *yaml.Node, line int, verb string) *Check {
	if n.Kind == yaml.MappingNode {
		// The long form of a watched check: {that: …, say: …, show: …}.
		mods, that := map[string]*yaml.Node{}, (*yaml.Node)(nil)
		p.fields(n, func(k string, key, v *yaml.Node) {
			switch k {
			case "that":
				that = v
			case "say", "show":
				mods[k] = v
			default:
				p.fail(key, "%q is not one of that, say, show", k)
			}
		})
		if that == nil {
			p.fail(n, "a check needs a that")
			return &Check{Line: line, Verb: verb}
		}
		return p.checkWith(that, line, verb, mods)
	}
	return p.checkWith(n, line, verb, nil)
}

func (p *checksParser) checkWith(n *yaml.Node, line int, verb string, mods map[string]*yaml.Node) *Check {
	c := &Check{Line: line, Verb: verb, Within: holdsWithin}
	if verb == "expect" {
		c.Within = expectWithin
	}
	if n.Kind != yaml.ScalarNode {
		p.fail(n, "a check is WHERE | FILTER")
		return c
	}
	c.Src = strings.Join(strings.Fields(n.Value), " ")
	where, filter, ok := strings.Cut(c.Src, " | ")
	if !ok {
		p.fail(n, "a check is WHERE | FILTER, and %q has no filter", c.Src)
		return c
	}
	var err error
	if c.Probe, err = parseProbe(strings.TrimSpace(where)); err != nil {
		p.fail(n, "%v", err)
	}
	if err := c.compile(filter); err != nil {
		p.fail(n, "the filter %q: %v", filter, err)
	}
	if v := mods["within"]; v != nil {
		c.Within = p.duration(v)
	}
	if v := mods["say"]; v != nil {
		c.Say = p.str(v)
	}
	if v := mods["show"]; v != nil {
		c.Show = p.checkWith(v, v.Line, "show", nil)
	}
	return c
}

func (c *Check) compile(filter string) error {
	q, err := gojq.Parse(filter)
	if err != nil {
		return err
	}
	c.query = q
	c.usesW = strings.Contains(filter, "$was")
	c.code, err = gojq.Compile(q, gojq.WithVariables([]string{"$was", "$last"}))
	return err
}

func parseProbe(where string) (Probe, error) {
	kind, rest, _ := strings.Cut(where, " ")
	rest = strings.TrimSpace(rest)
	switch kind {
	case "device":
		what, arg, _ := strings.Cut(rest, " ")
		if !deviceProbes[what] {
			return Probe{}, fmt.Errorf("%q is not a device probe: state, running, posture, ui, alert or app ID", where)
		}
		if (what == "app") != (arg != "") || arg != "" && !appIDRE.MatchString(arg) {
			return Probe{}, fmt.Errorf("%q: app takes an app's id, and the others take nothing", where)
		}
		return Probe{Kind: "device", Names: []string{what}, Arg: arg}, nil
	case "file":
		if rest == "" || !filepath.IsLocal(rest) {
			return Probe{}, fmt.Errorf("%q: a file is a path inside the app's repository", where)
		}
		return Probe{Kind: "file", Arg: rest}, nil
	case "web":
		u, err := url.Parse(rest)
		if err != nil || !strings.HasPrefix(rest, "https://") || strings.ContainsAny(rest, " \t") {
			return Probe{}, fmt.Errorf("%q: a page is an https:// address", where)
		}
		if err := publicPage(u); err != nil {
			return Probe{}, fmt.Errorf("%q: %w", where, err)
		}
		return Probe{Kind: "web", Arg: rest}, nil
	}
	var names []string
	for _, n := range strings.Split(where, ",") {
		if n = strings.TrimSpace(n); !sliceRE.MatchString(n) {
			return Probe{}, fmt.Errorf("%q is not a probe: a state slice of the app, device …, file PATH or web URL", where)
		}
		names = append(names, n)
	}
	return Probe{Kind: "slice", Names: names}, nil
}

// against holds the checks to the checklist: every id is a step's, and a
// restatement does not lead back to itself.
func (c *Checks) against(list *Checklist) error {
	var errs []error
	fail := func(line int, format string, args ...any) {
		errs = append(errs, &ParseError{c.Path, line, fmt.Sprintf(format, args...)})
	}
	for _, id := range c.ids() {
		s := c.Steps[id]
		if list.Step(id) == nil {
			fail(s.Line, "the checklist has no step %s", id)
		}
		for _, need := range s.Needs {
			if list.Step(need) == nil {
				fail(s.Line, "%s needs %s, which the checklist does not have", id, need)
			}
		}
		if c.loops(id, id, map[string]bool{}) {
			fail(s.Line, "%s needs itself", id)
		}
	}
	return errors.Join(errs...)
}

func (c *Checks) loops(from, id string, seen map[string]bool) bool {
	if s := c.Steps[id]; s != nil && !seen[id] {
		seen[id] = true
		for _, n := range s.Needs {
			if n == from || c.loops(from, n, seen) {
				return true
			}
		}
	}
	return false
}

// of holds the checks to the app they are read for: a file copied from
// another game is not this one's. A build installed beside the store app
// carries its id with a suffix (".dev", ".lab"), and is the same game.
func (c *Checks) of(app string) error {
	if c.App != "" && c.App != app && !strings.HasPrefix(app, c.App+".") {
		return fmt.Errorf("%s: these checks are for %s, not %s", c.Path, c.App, app)
	}
	return nil
}

// ids are the file's step ids, by line.
func (c *Checks) ids() []string {
	out := make([]string, 0, len(c.Steps))
	for id := range c.Steps {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return c.Steps[out[i]].Line < c.Steps[out[j]].Line })
	return out
}

// step is what the file says of a step, nil-safe.
func (c *Checks) step(id string) *StepChecks {
	if c == nil {
		return nil
	}
	return c.Steps[id]
}

// eachCheck visits every check in the file.
func (c *Checks) eachCheck(visit func(id string, ck *Check)) {
	see := func(id string, ck *Check) {
		visit(id, ck)
		if ck.Show != nil {
			visit(id, ck.Show)
		}
	}
	if c.Build != nil {
		see("build", c.Build)
	}
	for _, id := range c.ids() {
		s := c.Steps[id]
		for _, it := range s.Auto {
			if it.Check != nil {
				see(id, it.Check)
			}
		}
		for _, list := range [][]*Check{s.Given, s.Expect, s.Always, s.AtNext} {
			for _, ck := range list {
				see(id, ck)
			}
		}
	}
}

// eachAction visits every action in the file.
func (c *Checks) eachAction(visit func(id string, it Item)) {
	see := func(id string, items []Item) {
		for _, it := range items {
			if it.Check == nil {
				visit(id, it)
			}
		}
	}
	see("restore", c.Restore)
	for _, id := range c.ids() {
		s := c.Steps[id]
		see(id, s.Arrange)
		see(id, s.Fault)
		see(id, s.Auto)
	}
}
