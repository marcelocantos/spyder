// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/itchyny/gojq"
	"gopkg.in/yaml.v3"
)

// This file does the machine's part of a step: it carries out a script on an
// app through spyder, looks at the facts the checks name, and says of each
// check what was seen. It knows nothing of the run, the reviewer or the
// checklist.

// What became of a check. A step's own answer is the first of these that any
// of its checks has, in this order: broken, cannot, void, waiting, met.
const (
	CheckWaiting = "waiting" // not looked at, or not yet true
	CheckMet     = "met"     // seen
	CheckBroken  = "broken"  // looked for in time and not seen
	CheckVoid    = "void"    // proved nothing: already true, or not given
	CheckCannot  = "cannot"  // nothing answered
)

// Verbs is how the machine reaches the app and its device: one spyder verb
// at a time, the answer decoded.
type Verbs interface {
	Ask(ctx context.Context, verb string, args map[string]any, wait time.Duration) (any, error)
}

// errGone says the app is not there any more: it died, or was stopped.
var errGone = errors.New("the app stopped")

// errAbsent says the app is there and answers, and what a script would touch
// is not on its screen. That is something seen, not a failure to look: a row
// that is gone from a sheet is what a check is for.
type errAbsent struct{ target string }

func (e errAbsent) Error() string { return e.target + " is not on the screen" }

// How long the machine waits for the parts of a device that take time.
const (
	readWait    = 3 * time.Second  // one look at the app
	callWait    = 15 * time.Second // one call to it
	deviceWait  = 30 * time.Second // one thing asked of the device
	sessionWait = 30 * time.Second // the app connecting again after a start
	targetWait  = 3 * time.Second  // a target coming on screen
	pageWait    = 20 * time.Second // a web page
	lookEvery   = 100 * time.Millisecond
	filterWait  = 2 * time.Second // one filter over one fact
)

// machine works one app on one device.
type machine struct {
	verbs Verbs
	// device is the device as spyder knows it, and owner the reservation it
	// is worked under, when it has one.
	device, owner string
	// find is the app's session now, other than the one called old.
	find    func(ctx context.Context, old string) (AppSession, error)
	session AppSession
	root    string // the app's repository, for file probes
	client  *http.Client
	// kept holds what a file or a page said: neither changes in a pass.
	kept map[string]any
	// Pictures is where a picture of a failure is put; none when empty.
	pictures string
	// buildWait, when set, is in place of the default.
	buildWait time.Duration
}

func newMachine(verbs Verbs, device, owner, checksPath string, find func(context.Context, string) (AppSession, error)) *machine {
	return &machine{verbs: verbs, device: device, owner: owner, find: find, root: repositoryOf(checksPath),
		client: pageClient(), kept: map[string]any{}}
}

// repositoryOf is the nearest folder above path that is a git checkout, or
// path's own folder.
func repositoryOf(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	dir := filepath.Dir(path)
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if d == filepath.Dir(d) {
			return dir
		}
	}
}

// ── asking ─────────────────────────────────────────────────────────

func (m *machine) app(ctx context.Context, verb string, args map[string]any, wait time.Duration) (any, error) {
	args["session_id"] = m.session.ID
	v, err := m.verbs.Ask(ctx, verb, args, wait)
	if err != nil && (strings.Contains(err.Error(), "no such session") || strings.Contains(err.Error(), "stale session") ||
		strings.Contains(err.Error(), "has ended") || strings.Contains(err.Error(), "session closed") ||
		strings.Contains(err.Error(), "connection closed")) {
		return nil, errGone
	}
	return v, err
}

func (m *machine) dev(ctx context.Context, verb string, args map[string]any) (any, error) {
	args["device"] = m.device
	if m.owner != "" {
		args["owner"] = m.owner
	}
	return m.verbs.Ask(ctx, verb, args, deviceWait)
}

func (m *machine) call(ctx context.Context, method string, params map[string]any) (any, error) {
	if params == nil {
		params = map[string]any{}
	}
	v, err := m.app(ctx, "app_call", map[string]any{"method": method, "params": params, "timeout_ms": float64(callWait/time.Millisecond) - 2000}, callWait)
	if o, ok := v.(map[string]any); ok && err == nil {
		return o["result"], nil
	}
	return v, err
}

func (m *machine) slice(ctx context.Context, name string) (any, error) {
	return m.app(ctx, "app_state", map[string]any{"slice": name}, readWait)
}

// fact is what a probe reports now.
func (m *machine) fact(ctx context.Context, p Probe) (any, error) {
	switch p.Kind {
	case "slice":
		if len(p.Names) == 1 {
			return m.slice(ctx, p.Names[0])
		}
		out := map[string]any{}
		for _, n := range p.Names {
			v, err := m.slice(ctx, n)
			if err != nil {
				return nil, err
			}
			out[n] = v
		}
		return out, nil
	case "device":
		switch p.Names[0] {
		case "state":
			return m.dev(ctx, "device_state", map[string]any{})
		case "running":
			return m.dev(ctx, "is_running", map[string]any{"bundle_id": m.session.Bundle})
		case "posture":
			return m.dev(ctx, "posture", map[string]any{})
		case "ui":
			return m.dev(ctx, "ui_tree", map[string]any{"compact": true})
		case "alert":
			return m.dev(ctx, "system_alert", map[string]any{})
		case "app":
			return m.dev(ctx, "installed_version", map[string]any{"bundle_id": p.Arg})
		}
	case "file", "web":
		key := p.String()
		if v, ok := m.kept[key]; ok {
			return v, nil
		}
		read := m.readFile
		if p.Kind == "web" {
			read = m.readPage
		}
		v, err := read(ctx, p.Arg)
		if err == nil {
			m.kept[key] = v
		}
		return v, err
	}
	return nil, fmt.Errorf("no such probe: %s", p)
}

// maxFact bounds a file or a page that is read as a fact.
const maxFact = 8 << 20

// readFile reads a file of the app's repository. YAML and JSON are read as
// data, anything else as text. A link that leads out of the repository is
// refused: the root holds, not the path's spelling.
func (m *machine) readFile(_ context.Context, path string) (any, error) {
	root, err := os.OpenRoot(m.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(path))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxFact+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxFact {
		return nil, fmt.Errorf("%s is over %d bytes", path, maxFact)
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		var v any
		err = json.Unmarshal(raw, &v)
		return v, err
	case ".yaml", ".yml":
		var v any
		if err := yaml.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return asJSON(v)
	}
	return string(raw), nil
}

// asJSON turns what the YAML reader gives into what a filter reads.
func asJSON(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(raw, &out)
	return out, err
}

// ── looking ────────────────────────────────────────────────────────

// eval runs a check's filter over a fact. The answer is true or false (null
// is false); anything else is a filter that does not ask a question.
func (c *Check) eval(ctx context.Context, fact, was, last any) (bool, error) {
	v, err := c.value(ctx, fact, was, last)
	if err != nil {
		return false, err
	}
	switch v := v.(type) {
	case bool:
		return v, nil
	case nil:
		return false, nil
	}
	return false, fmt.Errorf("the filter gives %s, not true or false", brief(v))
}

// value is the one thing a filter gives.
func (c *Check) value(ctx context.Context, fact, was, last any) (any, error) {
	if c.code == nil {
		return nil, errors.New("no filter")
	}
	ctx, cancel := context.WithTimeout(ctx, filterWait)
	defer cancel()
	return only(c.code.RunWithContext(ctx, fact, was, last))
}

func only(it gojq.Iter) (any, error) {
	v, ok := it.Next()
	if !ok {
		return nil, nil
	}
	if err, bad := v.(error); bad {
		return nil, err
	}
	if _, more := it.Next(); more {
		return nil, errors.New("the filter gives more than one answer")
	}
	return v, nil
}

// brief is a value as one short piece of text.
func brief(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	s := string(raw)
	if len(s) > 400 {
		s = strings.ToValidUTF8(s[:400], "") + "…"
	}
	return s
}

// seen is what a check found in place of what it expected: what its `show`
// gives, or else the left side of the first comparison that did not hold.
func (c *Check) seen(ctx context.Context, m *machine, fact, was, last any) (looked, seen string) {
	if c.Show != nil {
		from := fact
		if c.Show.Probe.String() != c.Probe.String() {
			var err error
			if from, err = m.fact(ctx, c.Show.Probe); err != nil {
				return c.Show.Src, err.Error()
			}
		}
		v, err := c.Show.value(ctx, from, was, last)
		if err != nil {
			return c.Show.Src, err.Error()
		}
		return c.Show.Src, brief(v)
	}
	return explain(ctx, c.query, fact, []string{"$was", "$last"}, []any{was, last})
}

// explain finds the part of a filter that decided it, and what that part
// found: the first claim of an `and` that is not true, and of a comparison
// its left side. names and vals are the filter's variables.
func explain(ctx context.Context, q *gojq.Query, in any, names []string, vals []any) (looked, seen string) {
	if q == nil {
		return "", ""
	}
	run := func(q *gojq.Query) (any, error) {
		code, err := gojq.Compile(q, gojq.WithVariables(names))
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, filterWait)
		defer cancel()
		return only(code.RunWithContext(ctx, in, vals...))
	}
	if q.Term != nil && q.Term.Type == gojq.TermTypeQuery && len(q.Term.SuffixList) == 0 {
		return explain(ctx, q.Term.Query, in, names, vals)
	}
	switch q.Op {
	case gojq.OpPipe:
		left, err := run(q.Left)
		if err != nil {
			break
		}
		if len(q.Patterns) == 1 && q.Patterns[0].Name != "" {
			return explain(ctx, q.Right, in, append(names[:len(names):len(names)], q.Patterns[0].Name), append(vals[:len(vals):len(vals)], left))
		}
		if len(q.Patterns) == 0 && left != nil {
			return explain(ctx, q.Right, left, names, vals)
		}
	case gojq.OpAnd:
		if v, err := run(q.Left); err != nil || v != true {
			return explain(ctx, q.Left, in, names, vals)
		}
		return explain(ctx, q.Right, in, names, vals)
	case gojq.OpEq, gojq.OpNe, gojq.OpGt, gojq.OpLt, gojq.OpGe, gojq.OpLe:
		q = q.Left
	}
	v, err := run(q)
	if err != nil {
		return q.String(), err.Error()
	}
	return q.String(), brief(v)
}

// ── doing ──────────────────────────────────────────────────────────

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// do carries out one action, as many times as it says.
func (m *machine) do(ctx context.Context, it Item) error {
	for i := 0; i < max(it.Repeat, 1); i++ {
		if err := m.once(ctx, it); err != nil {
			if errors.Is(err, errGone) || ctx.Err() != nil {
				return err
			}
			return fmt.Errorf("%s: %w", it, err)
		}
	}
	return nil
}

func (it Item) String() string {
	switch it.Verb {
	case "call":
		return "call " + it.Method
	case "tap":
		return "tap " + it.Target
	case "swipe", "drag":
		return it.Verb + " " + it.Target + ":" + it.Dir
	case "key":
		return "key " + it.Key
	case "wait", "background":
		return it.Verb + " " + it.For.String()
	}
	return it.Verb
}

func (m *machine) once(ctx context.Context, it Item) error {
	switch it.Verb {
	case "call":
		_, err := m.call(ctx, it.Method, it.Params)
		return err
	case "tap":
		b, err := m.await(ctx, it.Target)
		if err != nil {
			return err
		}
		if err := m.touch(ctx, "finger_down", b.centre()); err != nil {
			return err
		}
		return m.touch(ctx, "finger_up", b.centre())
	case "swipe", "drag":
		return m.stroke(ctx, it)
	case "key":
		_, err := m.dev(ctx, "input_key", map[string]any{"key": it.Key})
		return err
	case "relaunch":
		if _, err := m.dev(ctx, "terminate_app", map[string]any{"bundle_id": m.session.Bundle}); err != nil {
			return err
		}
		return m.open(ctx, m.session.Bundle, m.session.ID)
	case "background":
		if _, err := m.dev(ctx, "input_key", map[string]any{"key": "home"}); err != nil {
			return err
		}
		if err := pause(ctx, it.For); err != nil {
			return err
		}
		return m.front(ctx)
	case "wait":
		return pause(ctx, it.For)
	}
	return nil // mark is the script's, not the device's
}

// open starts the app and takes up its new session, which is not the one
// called old. A start through spyder is silent from the first sample.
func (m *machine) open(ctx context.Context, bundle, old string) error {
	if _, err := m.dev(ctx, "launch_app", map[string]any{"bundle_id": bundle}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sessionWait)
	defer cancel()
	for {
		s, err := m.find(ctx, old)
		if err == nil && s.ID != "" {
			m.session = s
			if _, err = m.call(ctx, "audio_set_muted", map[string]any{"muted": true}); err == nil || noMuteControl(err) {
				return m.settle(ctx)
			}
		}
		if pause(ctx, lookEvery) != nil {
			return errors.New("the app did not connect after it was started")
		}
	}
}

// settle waits until an app that has just started keeps up. One answers from
// its first frame and may then stand still for seconds while it loads.
func (m *machine) settle(ctx context.Context) error {
	const prompt = time.Second
	for quick := 0; quick < 3; {
		from := time.Now()
		if _, err := m.app(ctx, "app_state", map[string]any{"slice": "review"}, sessionWait); err != nil {
			return err
		}
		if quick++; time.Since(from) > prompt {
			quick = 0
		}
		if err := pause(ctx, lookEvery); err != nil {
			return errors.New("the app did not settle after it was started")
		}
	}
	return nil
}

// front brings the app to the front, as it is, and waits until it answers:
// one that was in the background says nothing until it has drawn. An app
// that has died is not opened again: whoever closed it may have meant to.
func (m *machine) front(ctx context.Context) error {
	if _, err := m.app(ctx, "app_state", map[string]any{"slice": "review"}, 2*time.Second); errors.Is(err, errGone) {
		return err
	}
	if _, err := m.dev(ctx, "launch_app", map[string]any{"bundle_id": m.session.Bundle}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sessionWait)
	defer cancel()
	for {
		_, err := m.app(ctx, "app_state", map[string]any{"slice": "review"}, readWait)
		if err == nil || errors.Is(err, errGone) {
			return err
		}
		if pause(ctx, lookEvery) != nil {
			return errors.New("the app did not answer after it was brought to the front")
		}
	}
}

type point struct{ x, y float64 }

func (m *machine) touch(ctx context.Context, kind string, at point) error {
	args := map[string]any{"type": kind, "x": at.x, "y": at.y}
	if m.owner != "" {
		args["owner"] = m.owner
	}
	_, err := m.app(ctx, "app_input", args, callWait)
	return err
}

// strokeMoves is how many moves a stroke is made of, and strokeSpan how much
// of the target's width or height it crosses.
const (
	strokeMoves = 6
	strokeSpan  = 0.5
)

// stroke draws one finger across a target. A drag stands still before it is
// let go. A touch takes spyder about 50 ms to deliver, so a swipe is a slow
// one: it turns what it touches, and is no test of how that coasts.
func (m *machine) stroke(ctx context.Context, it Item) error {
	b, err := m.await(ctx, it.Target)
	if err != nil {
		return err
	}
	at, dx, dy := b.centre(), 0.0, 0.0
	switch it.Dir {
	case "left":
		dx = -b.w
	case "right":
		dx = b.w
	case "up":
		dy = -b.h
	case "down":
		dy = b.h
	}
	from := point{at.x - dx*strokeSpan/2, at.y - dy*strokeSpan/2}
	if err := m.touch(ctx, "finger_down", from); err != nil {
		return err
	}
	to := from
	for i := 1; i <= strokeMoves; i++ {
		k := strokeSpan * float64(i) / strokeMoves
		to = point{from.x + dx*k, from.y + dy*k}
		if err := m.touch(ctx, "finger_motion", to); err != nil {
			return err
		}
	}
	if it.Verb == "drag" {
		for i := 0; i < 3; i++ {
			if err := pause(ctx, lookEvery); err != nil {
				return err
			}
			if err := m.touch(ctx, "finger_motion", to); err != nil {
				return err
			}
		}
	}
	return m.touch(ctx, "finger_up", to)
}

// box is a rectangle as a share of the screen.
type box struct{ x, y, w, h float64 }

func (b box) centre() point { return point{b.x + b.w/2, b.y + b.h/2} }

// await waits for a target to be on the screen.
func (m *machine) await(ctx context.Context, target string) (box, error) {
	until := time.Now().Add(targetWait)
	for {
		b, err := m.target(ctx, target)
		if err == nil || errors.Is(err, errGone) || time.Now().After(until) {
			return b, err
		}
		if err := pause(ctx, lookEvery); err != nil {
			return b, err
		}
	}
}

// target finds a target on the screen now: one the app exports for a finger
// (its hit_targets), then an element of its layout, then a row of an open
// sheet (settings.credits), or `outside` the open sheet.
func (m *machine) target(ctx context.Context, id string) (box, error) {
	if !strings.Contains(id, ".") && id != "outside" {
		if v, err := m.slice(ctx, "hit_targets"); err != nil {
			return box{}, err
		} else if b, ok := hitTarget(v, id); ok {
			return b, nil
		}
	}
	if sheet, _, ok := strings.Cut(id, "."); ok {
		// A sheet that is on its way out still has its rows on screen, and
		// a tap on one goes nowhere.
		if v, err := m.slice(ctx, "overlays"); err != nil {
			return box{}, err
		} else if closing(v, sheet) {
			return box{}, errAbsent{id}
		}
	}
	v, err := m.slice(ctx, "layout")
	if err != nil {
		return box{}, err
	}
	if b, ok := layoutTarget(v, id); ok {
		return b, nil
	}
	return box{}, errAbsent{id}
}

// closing says a sheet is on screen only because it has not faded out yet.
func closing(overlays any, sheet string) bool {
	out := false
	for _, e := range list(field(overlays, "stack")) {
		if field(e, "id") == sheet {
			if field(e, "closing") != true {
				return false
			}
			out = true
		}
	}
	return out
}

func hitTarget(v any, id string) (box, bool) {
	for _, t := range list(field(v, "targets")) {
		if field(t, "id") != id || field(t, "enabled") == false {
			continue
		}
		if n := numbers(field(t, "bbox_norm")); len(n) == 4 {
			return box{n[0], n[1], n[2], n[3]}, true
		}
	}
	return box{}, false
}

func layoutTarget(v any, id string) (box, bool) {
	w, _ := field(v, "surface", "w").(float64)
	h, _ := field(v, "surface", "h").(float64)
	if w <= 0 || h <= 0 {
		return box{}, false
	}
	names := map[string]bool{id: true}
	if sheet, row, ok := strings.Cut(id, "."); ok {
		names["overlay."+sheet+".item."+row] = true
	}
	// The last of a name is the one on top: a sheet opened while the same
	// one is fading out stands over it.
	var panel, found []float64
	for _, e := range list(field(v, "elements")) {
		n := numbers(field(e, "rect"))
		if len(n) != 4 {
			n = numbers(field(e, "bbox"))
		}
		if len(n) != 4 {
			continue
		}
		name, _ := field(e, "id").(string)
		if names[name] {
			found = n
		}
		if field(e, "kind") == "panel" {
			panel = n
		}
	}
	if found != nil {
		return box{found[0] / w, found[1] / h, found[2] / w, found[3] / h}, true
	}
	if id != "outside" || panel == nil {
		return box{}, false
	}
	// Outside the sheet: half way across the larger gap, above or below it.
	above, below := panel[1], h-(panel[1]+panel[3])
	y := above / 2
	if below > above {
		y = h - below/2
	}
	return box{0.5, y / h, 0, 0}, max(above, below) > 1
}

func field(v any, path ...string) any {
	for _, p := range path {
		o, _ := v.(map[string]any)
		v = o[p]
	}
	return v
}

func list(v any) []any { l, _ := v.([]any); return l }

func numbers(v any) []float64 {
	var out []float64
	for _, e := range list(v) {
		if n, ok := e.(float64); ok {
			out = append(out, n)
		}
	}
	return out
}

// ── a step ─────────────────────────────────────────────────────────

// Result is what became of one check.
type Result struct {
	Said  string // what was expected
	State string
	// Looked is the part of the filter that decided it, and Seen what that
	// part found (or, for a check that was not looked at, why).
	Looked  string
	Seen    string
	Picture string
}

// Outcome is what became of a step's script.
type Outcome struct {
	State  string
	Checks []Result
	// Why is what stopped it, when that was not a check: a set-up that
	// failed, a target that never came.
	Why string
	// Gone says the app died.
	Gone bool
}

// failed is the check that decided an outcome that is not met.
func (o Outcome) failed() Result {
	for _, r := range o.Checks {
		if r.State == o.State {
			return r
		}
	}
	return Result{State: o.State, Seen: o.Why}
}

func worst(rs []Result) string {
	state := CheckMet
	rank := map[string]int{CheckMet: 0, CheckWaiting: 1, CheckVoid: 2, CheckCannot: 3, CheckBroken: 4}
	for _, r := range rs {
		if rank[r.State] > rank[state] {
			state = r.State
		}
	}
	return state
}

// checksOf are a script's checks as they stand before it runs.
func (s *StepChecks) checksOf() []Result {
	var out []Result
	for _, it := range s.Auto {
		if it.Check != nil {
			out = append(out, Result{Said: it.Check.said(), State: CheckWaiting})
		}
	}
	return out
}

func (c *Check) said() string {
	if c.Say != "" {
		return c.Say
	}
	return c.Src
}

// run does an automatic step, with the app in front before it and after it: a
// script that stops half way may stop in the browser it opened, and an app
// that is not in front answers nothing. An app that cannot be brought to
// answer is gone.
func (m *machine) run(ctx context.Context, s *StepChecks, fault bool) Outcome {
	if _, err := m.app(ctx, "app_state", map[string]any{"slice": "review"}, 2*time.Second); err != nil {
		if err := m.front(ctx); err != nil {
			out := Outcome{State: CheckCannot, Checks: s.checksOf(), Why: err.Error(), Gone: ctx.Err() == nil}
			if len(out.Checks) > 0 {
				out.Checks[0].State, out.Checks[0].Seen = CheckCannot, out.Why
			}
			return out
		}
	}
	out := m.script(ctx, s, fault)
	if out.State != CheckMet && !out.Gone && ctx.Err() == nil {
		out.Gone = m.front(ctx) != nil
	}
	return out
}

// script does a step's set-up, then with fault its fault, then
// its script. It stops at the first action it cannot do, at the first check
// that proved nothing, and at the end of the group of checks in which one did
// not hold: the facts that stand side by side are all looked at, and nothing
// is built on one that failed.
func (m *machine) script(ctx context.Context, s *StepChecks, fault bool) Outcome {
	out := Outcome{Checks: s.checksOf()}
	stop := func(what string, err error) Outcome {
		out.State, out.Why, out.Gone = CheckCannot, what+err.Error(), errors.Is(err, errGone)
		var gap errAbsent
		if what == "" && errors.As(err, &gap) {
			out.State, out.Why = CheckBroken, gap.Error()
		}
		for i := range out.Checks {
			r := &out.Checks[i]
			if r.State == CheckWaiting {
				r.State, r.Seen = out.State, out.Why
				if out.State == CheckBroken && m.pictures != "" {
					r.Picture = m.picture(ctx, s.ID)
				}
				break
			}
		}
		return out
	}
	set := s.Arrange
	if fault {
		set = append(append([]Item{}, s.Arrange...), s.Fault...)
	}
	for _, it := range set {
		if err := m.do(ctx, it); err != nil {
			return stop("it could not be set up: ", err)
		}
	}
	was := map[string]any{}
	remember := func() error {
		for _, it := range s.Auto {
			if it.Check != nil && it.Check.usesW {
				v, err := m.fact(ctx, it.Check.Probe)
				if err != nil {
					return err
				}
				was[it.Check.Probe.String()] = v
			}
		}
		return nil
	}
	if err := remember(); err != nil {
		return stop("", err)
	}
	early := map[int]bool{} // expects that were true before their action
	n := 0
	for i, it := range s.Auto {
		if it.Check == nil {
			if worst(out.Checks[:n]) != CheckMet {
				break
			}
			if it.moves() {
				for j := i + 1; j < len(s.Auto) && !s.Auto[j].moves(); j++ {
					if c := s.Auto[j].Check; c != nil && c.Verb == "expect" {
						fact, err := m.fact(ctx, c.Probe)
						if errors.Is(err, errGone) {
							return stop("", err)
						}
						// Not answering yet, or with nothing the filter can
						// read, is not true yet.
						if err == nil {
							early[j], _ = c.eval(ctx, fact, was[c.Probe.String()], nil)
						}
					}
				}
			}
			var err error
			if it.Verb == "mark" {
				err = remember()
			} else {
				err = m.do(ctx, it)
			}
			if err != nil {
				return stop("", err)
			}
			continue
		}
		r := &out.Checks[n]
		n++
		// What proved nothing ends the script there: every later check took
		// it for granted, and one that failed would blame the app for it.
		if early[i] {
			r.State, r.Seen = CheckVoid, "it was already so before the machine did anything"
			break
		}
		if err := m.look(ctx, it.Check, was[it.Check.Probe.String()], r); err != nil {
			return stop("", err)
		}
		if r.State == CheckBroken && it.Verb == "given" {
			r.State = CheckVoid
			break
		}
		if r.State == CheckBroken && m.pictures != "" {
			r.Picture = m.picture(ctx, s.ID)
		}
	}
	out.State = worst(out.Checks)
	if out.State == CheckWaiting { // the script ended before its last checks
		for _, r := range out.Checks {
			if r.State != CheckMet && r.State != CheckWaiting {
				out.State = r.State
			}
		}
	}
	if out.State == CheckCannot {
		out.Why = out.failed().Seen
	}
	return out
}

// look waits for a check's fact, for as long as the check allows, and fills
// in what became of it. An error is one that ends the step.
func (m *machine) look(ctx context.Context, c *Check, was any, r *Result) error {
	until := time.Now().Add(c.Within)
	var last any
	for {
		fact, err := m.fact(ctx, c.Probe)
		if errors.Is(err, errGone) || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if last == nil {
			last = fact
		}
		var ok bool
		var ferr error
		if err == nil {
			if ok, ferr = c.eval(ctx, fact, was, last); ok {
				r.State = CheckMet
				r.Looked, r.Seen = c.seen(ctx, m, fact, was, last)
				return nil
			}
		}
		if time.Now().After(until) {
			switch {
			case err != nil:
				r.State, r.Seen = CheckCannot, "no answer: "+err.Error()
			case ferr != nil:
				r.State, r.Looked, r.Seen = CheckBroken, c.Src, ferr.Error()
			default:
				r.State = CheckBroken
				r.Looked, r.Seen = c.seen(ctx, m, fact, was, last)
			}
			return nil
		}
		last = fact
		if err := pause(ctx, lookEvery); err != nil {
			return err
		}
	}
}

// picture keeps what was on the app's screen. The pill is not in it.
func (m *machine) picture(ctx context.Context, step string) string {
	path := filepath.Join(m.pictures, step+".png")
	if _, err := m.app(ctx, "app_screenshot", map[string]any{"path": path}, callWait); err != nil {
		return ""
	}
	return path
}
