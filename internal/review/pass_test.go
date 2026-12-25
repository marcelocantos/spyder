// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// game is a small game behind spyder: a door, a lamp and a bell, a sheet with
// one row, a process that can die. It stands in for spyder and the app both.
type game struct {
	mu   sync.Mutex
	cond *sync.Cond

	life  int // counts processes; 0 is not running
	build string
	muted bool
	// dialIn says the app reached spyder by itself, as the reviewer's own does.
	dialIn bool
	loud   int // times it could be heard while the machine had it
	door   string
	lamp   bool
	rung   float64
	sheet  string // the sheet that is open

	stuck map[string]bool // methods that do nothing
	// muteFails makes audio_set_muted {muted:true} fail; asleep makes the
	// app answer nothing, as one in the background; slow is the method that
	// does not return until the context that asked it ends.
	muteFails, asleep bool
	// muting is told of each mute as it arrives.
	muting func()
	// dies is the method in which the app dies.
	dies  string
	calls []string

	// personal says the phone is somebody's own; use is what it shows of them.
	personal bool
	use      Use
	useErr   error
	launched int // times the app was brought to the front

	pill  string
	taps  int
	shown []string // every pill, and what was said with it
	log   []string
}

func newGame() *game {
	g := &game{life: 1, build: "one", door: "shut", stuck: map[string]bool{}}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *game) id() string { return fmt.Sprintf("life-%d", g.life) }

func (g *game) Ready(context.Context) error { return nil }
func (g *game) Identify(ctx context.Context, name string) (Phone, error) {
	return warm.Identify(ctx, name)
}
func (g *game) Personal(Phone) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.personal
}
func (g *game) Use(context.Context, Phone) (Use, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.use, g.useErr
}
func (g *game) Sessions(context.Context, string) ([]AppSession, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.life == 0 {
		return nil, nil
	}
	return []AppSession{{ID: g.id(), Device: "SERIAL-1", Phone: ownPhone, Bundle: "com.example.game", DialIn: g.dialIn}}, nil
}

func (g *game) gone(session any) error {
	if g.life == 0 || session != g.id() {
		return errors.New("spyder: no such session")
	}
	return nil
}

func (g *game) State(_ context.Context, session string) (AppState, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.gone(session); err != nil {
		return AppState{}, err
	}
	st := AppState{Boot: g.id(), Run: 1, TapCount: uint64(g.taps)}
	for i := range g.taps {
		st.Taps = append(st.Taps, struct {
			N      uint64 `json:"n"`
			Button string `json:"button"`
			Seq    uint64 `json:"seq"`
		}{uint64(i + 1), "begin", 0})
	}
	return st, nil
}

func (g *game) Call(_ context.Context, session, method string, p map[string]any) (AppState, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.cond.Broadcast()
	if err := g.gone(session); err != nil {
		return AppState{}, err
	}
	g.pill, _ = p["pill"].(string)
	say, _ := p["say"].(string)
	g.shown = append(g.shown, strings.TrimSpace(g.pill+" "+say))
	return AppState{}, nil
}

func (g *game) Ask(_ context.Context, verb string, a map[string]any, _ time.Duration) (any, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.cond.Broadcast()
	switch verb {
	case "launch_app":
		g.launched++
		if g.life <= 0 {
			g.life = -g.life + 1
			g.muted = true
		}
		return map[string]any{}, nil
	case "terminate_app":
		g.life = -g.life
		return map[string]any{}, nil
	}
	if g.life <= 0 || a["session_id"] != g.id() {
		return nil, errors.New("spyder: no such session")
	}
	if g.asleep {
		if m, _ := a["method"].(string); m != "" {
			g.calls = append(g.calls, m)
		}
		return nil, errors.New("spyder: the app did not answer in time")
	}
	switch verb {
	case "app_methods":
		return map[string]any{"methods": []any{map[string]any{"name": "open"}, map[string]any{"name": "reset"}, map[string]any{"name": "light"}, map[string]any{"name": "ring"}}}, nil
	case "app_state_slices":
		return map[string]any{"slices": []any{
			map[string]any{"name": "room", "example": map[string]any{"door": "shut", "lamp": true, "rung": 1.0, "build": "x", "note": nil}},
			map[string]any{"name": "layout"}, map[string]any{"name": "hit_targets"}, map[string]any{"name": "overlays"},
		}}, nil
	case "app_input":
		if a["type"] == "finger_up" && g.sheet == "" {
			g.sheet = "menu"
		}
		return map[string]any{}, nil
	case "app_state":
		switch a["slice"] {
		case "room":
			return map[string]any{"door": g.door, "lamp": g.lamp, "rung": g.rung, "build": g.build, "note": nil}, nil
		case "review":
			return map[string]any{}, nil
		case "overlays":
			return map[string]any{"stack": []any{map[string]any{"id": "menu", "closing": g.sheet == "closing"}}}, nil
		case "hit_targets":
			return map[string]any{"targets": []any{map[string]any{"id": "gear", "enabled": true, "bbox_norm": []any{0.8, 0.0, 0.2, 0.1}}}}, nil
		case "layout":
			e := []any{}
			if g.sheet != "" {
				e = append(e, map[string]any{"id": "overlay.menu", "kind": "panel", "rect": []any{10.0, 20.0, 80.0, 40.0}},
					map[string]any{"id": "overlay.menu.item.quit", "kind": "button", "rect": []any{10.0, 30.0, 80.0, 10.0}})
			}
			return map[string]any{"surface": map[string]any{"w": 100.0, "h": 200.0}, "elements": e}, nil
		}
		return nil, errors.New("unknown slice")
	case "app_call":
		method, _ := a["method"].(string)
		params, _ := a["params"].(map[string]any)
		g.calls = append(g.calls, method)
		if g.dies == method {
			g.dies = ""
			g.life = -g.life
			return nil, errors.New("spyder: no such session")
		}
		if !g.muted && strings.HasPrefix(g.pill, "Checking ") {
			g.loud++
		}
		if g.stuck[method] {
			return map[string]any{"result": map[string]any{}}, nil
		}
		switch method {
		case "audio_status":
			return map[string]any{"result": map[string]any{"muted": g.muted}}, nil
		case "audio_set_muted":
			if g.muting != nil && params["muted"] == true {
				g.muting()
			}
			if g.muteFails && params["muted"] == true {
				return nil, errors.New("spyder app_call: SDL device gain operation failed")
			}
			g.muted = params["muted"] == true
		case "open":
			g.door = "open"
		case "light":
			g.lamp = true
		case "ring":
			g.rung++
		case "reset":
			g.door, g.lamp, g.sheet = "shut", false, ""
		}
		return map[string]any{"result": map[string]any{}}, nil
	}
	return nil, fmt.Errorf("%s is not something this game's spyder does", verb)
}

// until waits for something to be so; it is looked at whenever anything
// happens to the game.
func (g *game) until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	late := false
	timer := time.AfterFunc(60*time.Second, func() { g.mu.Lock(); late = true; g.cond.Broadcast(); g.mu.Unlock() })
	defer timer.Stop()
	g.mu.Lock()
	defer g.mu.Unlock()
	for !ok() {
		if late {
			t.Fatalf("never happened: %s\nshown: %q\nlog:\n%s", what, g.shown, strings.Join(g.log, "\n"))
		}
		g.cond.Wait()
	}
}

func (g *game) do(change func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change()
	g.cond.Broadcast()
}

const roomList = `# Room: review
## Pass 1: Phone <!-- on=phone -->
- [ ] **Phone:** Open the door → it is open <!-- r:door -->
- [ ] **Phone:** Look around → it is a nice room <!-- r:look -->
- [ ] **Phone:** Light the lamp → it is lit <!-- r:lamp -->
- [ ] **Phone:** Ring the bell → it rings <!-- r:bell -->
- [ ] **Phone:** "Doors and lamps" → they work <!-- r:both -->
`

const roomChecks = `app: com.example.game
build: room | .build
restore:
  - call: reset
steps:
  door:
    arrange: [{call: reset}]
    auto:
      - call: open
      - {expect: room | .door == "open", within: 300ms, say: the door is open}
    fault: [{call: open}]
  lamp:
    arrange: [{call: reset}]
    auto:
      - call: light
      - {expect: room | .lamp, within: 300ms}
    fault: [{call: light}]
  bell:
    auto:
      - call: ring
      - {expect: room | .rung == $was.rung + 1, within: 300ms}
  both: {needs: [door, lamp]}
`

type room struct {
	*rig
	g    *game
	stop context.CancelFunc
	done chan struct{}
}

func newRoom(t *testing.T, checks string) *room {
	t.Helper()
	r := &room{rig: newRig(t, roomList), g: newGame()}
	if err := os.WriteFile(checksPath(r.path), []byte(checks), 0o644); err != nil {
		t.Fatal(err)
	}
	r.start(StartOptions{})
	r.c.logf = r.note
	return r
}

func (r *room) note(format string, a ...any) {
	r.g.do(func() { r.g.log = append(r.g.log, fmt.Sprintf(format, a...)) })
}

func (r *room) conduct() {
	ctx, cancel := context.WithCancel(context.Background())
	r.stop, r.done = cancel, make(chan struct{})
	c := r.c
	go func() {
		defer close(r.done)
		if err := c.Conduct(ctx, r.g); err != nil {
			r.note("%v", err)
		}
	}()
	r.t.Cleanup(r.halt)
}

func (r *room) halt() {
	r.stop()
	<-r.done
}

// again is the command run a second time on the same run.
func (r *room) again() {
	r.t.Helper()
	c, err := Resume(r.store, r.cfg, "com.example.game", func() time.Time { return r.now }, r.note)
	if err != nil {
		r.t.Fatal(err)
	}
	r.c = c
}

func (r *room) logged(part string) func() bool {
	return func() bool {
		for _, l := range r.g.log {
			if strings.Contains(l, part) {
				return true
			}
		}
		return false
	}
}

func (r *room) said(part string) func() bool {
	return func() bool {
		for _, l := range r.g.shown {
			if strings.Contains(l, part) {
				return true
			}
		}
		return false
	}
}

func (r *room) fact(step string) StepFact {
	r.t.Helper()
	facts, err := r.store.Steps(1)
	if err != nil {
		r.t.Fatal(err)
	}
	return facts[step]["phone"]
}

func TestATapGivesTheAppToTheMachineWhichTicksWhatItSaw(t *testing.T) {
	r := newRoom(t, roomChecks)
	r.g.dialIn = true
	r.conduct()
	r.g.until(t, "the pill counts the checks", r.said("1 step + 3 checks"))
	r.g.do(func() { r.g.taps++ })
	r.g.until(t, "the report", r.said("The machine passed 3 steps. 1 step for you. Tap next."))
	for _, id := range []string{"door", "lamp", "bell", "both"} {
		if r.boxOf(id) != "[x]" {
			t.Errorf("r:%s is not ticked", id)
		}
	}
	if r.boxOf("look") != "[ ]" {
		t.Error("the reviewer's own step is ticked")
	}
	if f := r.fact("door"); f.By != ByMachine || f.Build != "one" {
		t.Errorf("the door passed by %q on build %q", f.By, f.Build)
	}
	if f := r.fact("both"); f.By != ByNeeds {
		t.Errorf("the restatement passed by %q", f.By)
	}
	r.g.do(func() {
		if r.g.loud > 0 {
			t.Errorf("the game could be heard %d times during the pass", r.g.loud)
		}
		if r.g.muted {
			t.Error("the game is left silent")
		}
		if r.g.calls[len(r.g.calls)-2] != "reset" {
			t.Errorf("the restore is not what came last before the sound: %v", r.g.calls)
		}
	})
	show := r.c.Tap("phone", "next")
	wantSay(t, show, "Look around")
	if show.Pill != "1/1" {
		t.Errorf("pill %q", show.Pill)
	}
}

func TestAFailedStepIsNotTickedAndComesFirst(t *testing.T) {
	r := newRoom(t, roomChecks)
	r.g.stuck["light"] = true
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the report", r.said("The machine passed 2 steps. 1 failed, and comes first."))
	if r.boxOf("lamp") != "[ ]" || r.boxOf("both") != "[ ]" {
		t.Error("a step that failed, or what restates it, is ticked")
	}
	// The place is the machine's lamp, before the reviewer's own step.
	wantSay(t, r.c.Tap("phone", "next"), "Light the lamp", "The machine checked this, and it failed.", "It saw: false")
	wantSay(t, r.c.Tap("phone", "next"), "Look around")
	if r.boxOf("lamp") != "[x]" || r.boxOf("both") != "[x]" {
		t.Error("the reviewer passed it by eye and it is not ticked")
	}
	if s := r.c.Status(); !strings.Contains(s, "r:lamp failed, and you passed it by eye: expected room | .lamp; saw false") {
		t.Errorf("the disagreement is not kept:\n%s", s)
	}
}

func TestACheckThatWasAlreadyTrueProvesNothing(t *testing.T) {
	r := newRoom(t, strings.Replace(roomChecks, "  lamp:\n    arrange: [{call: reset}]", "  lamp:\n    arrange: [{call: light}]", 1))
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the report", r.said("1 could not be judged, and is with yours. 2 steps for you."))
	if r.boxOf("lamp") != "[ ]" {
		t.Error("a check that proved nothing ticked its step")
	}
	if s := r.c.Status(); !strings.Contains(s, "r:lamp proved nothing") {
		t.Errorf("status does not say so:\n%s", s)
	}
}

func TestATapStopsThePassAfterTheStepItIsOn(t *testing.T) {
	// The first step waits for the door, which opens once the tap is in.
	r := newRoom(t, strings.Replace(roomChecks, "within: 300ms, say", "within: 1m, say", 1))
	r.g.stuck["open"] = true
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the first step", r.said("Checking 1/3"))
	r.g.do(func() { r.g.taps++ })
	r.g.until(t, "the pill answers", r.said("Stopping"))
	r.g.do(func() { r.g.door = "open" })
	r.g.until(t, "the report", r.said("you tapped the pill. The machine passed 1 step. 2 are left for the machine, after yours."))
	if r.boxOf("door") != "[x]" || r.boxOf("lamp") != "[ ]" {
		t.Error("the step it was on is not finished, or another was begun")
	}
	// What is left is offered at the end of the reviewer's own.
	wantSay(t, r.c.Tap("phone", "next"), "Look around")
	wantSay(t, r.c.Tap("phone", "next"), "The machine has 2 checks left. Tap next and it does them.")
	r.c.Tap("phone", "next")
	r.g.until(t, "the rest", r.said("The machine passed 3 steps. Nothing needs you."))
}

func TestAnAppThatDiesEndsThePassAndIsPutBackWhenItReturns(t *testing.T) {
	r := newRoom(t, roomChecks)
	r.g.dies = "light"
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the death is seen", r.logged("r:lamp cannot"))
	r.g.do(func() {
		if n := len(r.g.calls); r.g.calls[n-1] != "light" {
			t.Errorf("something was asked of the app after it died: %v", r.g.calls)
		}
		r.g.life = -r.g.life + 1 // the reviewer opens it again
	})
	r.g.until(t, "the report waits on the pill", r.said("Review · Phone · 1 passed, 1 left"))
	r.g.do(func() {
		if r.g.calls[len(r.g.calls)-2] != "reset" {
			t.Errorf("the app was not put back: %v", r.g.calls)
		}
	})
	if r.boxOf("door") != "[x]" || r.boxOf("lamp") != "[ ]" || r.boxOf("bell") != "[ ]" {
		t.Error("the ticks are not those of the steps that were seen to pass")
	}
	wantSay(t, r.c.Tap("phone", "begin"), "the app stopped", "1 could not be judged", "1 is left for the machine")
	r.halt()
	r.again()
	if n, _ := r.c.Arm(); n != 1 {
		t.Errorf("%d steps are offered again, not the one that was not run", n)
	}
	r.conduct()
	r.g.until(t, "the rest", r.said("The machine passed 2 steps."))
}

func TestAnAppThatWasClosedIsNotOpenedAgain(t *testing.T) {
	g := newGame()
	m := newMachine(g, "phone", "", "x.yaml", nil)
	m.session = AppSession{ID: "life-1", Bundle: "com.example.game"}
	g.life = -1
	c, err := ParseChecks("c.yaml", []byte("steps:\n  aaa: {auto: [{holds: room | .lamp}]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if out := m.run(context.Background(), c.Steps["aaa"], false); out.State != CheckCannot || !out.Gone {
		t.Errorf("%+v", out)
	}
	if g.life != -1 {
		t.Error("the machine opened an app somebody had closed")
	}
}

func TestStoppingTheCommandPutsTheAppBack(t *testing.T) {
	r := newRoom(t, strings.Replace(roomChecks, "within: 300ms, say", "within: 1m, say", 1))
	r.g.stuck["open"] = true
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the first step", r.said("Checking 1/3"))
	r.halt()
	if r.g.calls[len(r.g.calls)-2] != "reset" || r.g.muted {
		t.Errorf("left as it was in the middle of a step: %v, muted %v", r.g.calls, r.g.muted)
	}
	if r.fact("door").Verdict != VerdictNone {
		t.Error("a step cut off in the middle has a verdict")
	}
	r.again()
	defer r.c.Release()
	if n, _ := r.c.Arm(); n != 3 {
		t.Errorf("%d steps left, not all 3", n)
	}
}

func TestANewBuildOpensTheMachinesStepsAgain(t *testing.T) {
	r := newRoom(t, roomChecks)
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the report", r.said("The machine passed 3 steps."))
	r.c.Tap("phone", "next")
	r.c.Tap("phone", "next") // r:look, by the reviewer
	r.g.do(func() { r.g.build = "two"; r.g.life++ })
	r.g.until(t, "the old verdicts go", r.logged("3 steps the machine did on the old one open again"))
	r.halt()
	if r.boxOf("door") != "[ ]" || r.boxOf("both") != "[ ]" {
		t.Error("a tick from the old build stands")
	}
	if r.boxOf("look") != "[x]" {
		t.Error("the reviewer's own verdict did not outlive the build")
	}
}

func TestChecksThatCannotBeReadLeaveEveryStepToTheReviewer(t *testing.T) {
	r := newRoom(t, "steps:\n  door: {auto: [{call: open}]}\n  nope: {needs: [door]}\n")
	if show := r.c.Attach("phone", true); show.Word != "Checks not loaded" || !strings.Contains(show.Pill, "5 steps") {
		t.Errorf("the pill says %q, %q", show.Word, show.Pill)
	}
	if s := r.c.Status(); !strings.Contains(s, "CHECKS NOT LOADED") || !strings.Contains(s, ".checks.yaml:2: this script checks nothing") {
		t.Errorf("status:\n%s", s)
	}
}

func TestEveryFaultInAChecksFileIsNamedWithItsLine(t *testing.T) {
	_, err := ParseChecks("c.yaml", []byte(`app: x
steps:
  aaa:
    auto:
      - expect: room | .door
      - shell: rm
  bbb:
    auto:
      - tap: gear
      - expect: room | .door ==
  ccc: {needs: [aaa], ask: Is it so}
  ddd:
    auto:
      - swipe: gear:sideways
      - {holds: "file ../secret | true"}
      - {holds: "web http://example.com | true"}
  aaa: {ask: again}
  eee: {fault: [{key: home}], waits: a while}
`))
	if err == nil {
		t.Fatal("no fault found")
	}
	for _, want := range []string{
		"c.yaml:5: an expect follows from an action", `c.yaml:6: "shell" is not an action`, "c.yaml:10: the filter",
		"c.yaml:11: ccc mixes", "c.yaml:14: swipe is TARGET:", "c.yaml:15: \"file ../secret\"", "c.yaml:16: \"web http",
		`c.yaml:17: "aaa" is given twice`, "c.yaml:18: the only key is back",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("not said: %s", want)
		}
	}
	if t.Failed() {
		t.Log(err)
	}
}

func TestChecksAreHeldAgainstWhatTheAppHas(t *testing.T) {
	r := newRoom(t, roomChecks)
	ctx := context.Background()
	if out, err := CheckApp(ctx, r.g, r.cfg, Options{}, "com.example.game"); err != nil || !strings.Contains(out, "com.example.game one") {
		t.Fatalf("%q, %v", out, err)
	}
	bad := `targets: 'file rows.json | .rows'
steps:
  door:
    auto:
      - call: opne
      - tap: gear
      - tap: menu.quit
      - tap: menu.quti
      - expect: room | .dor == "open" and (.note.text | test("x") | not)
      - expect: rooms | .door == "open"
`
	if err := os.WriteFile(checksPath(r.path), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(r.path), "rows.json"), []byte(`{"rows": ["menu.quit"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := CheckApp(ctx, r.g, r.cfg, Options{}, "com.example.game")
	if err == nil {
		t.Fatal("nothing wrong found")
	}
	for _, want := range []string{":5: the app has no method opne", ":8: the app has no target menu.quti", ":9: room: there is no .dor: it has build, door", ":10: the app has no state slice rooms"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("not said: %s", want)
		}
	}
	if n := strings.Count(err.Error(), "\n") + 1; n != 4 || t.Failed() {
		t.Errorf("%d faults, not 4:\n%v", n, err)
	}
}

func TestAStepThatPassesWithItsFaultInPlaceIsReported(t *testing.T) {
	r := newRoom(t, roomChecks)
	var log []string
	prove := func() error {
		return Prove(context.Background(), r.g, r.cfg, Options{}, "com.example.game", nil, func(f string, a ...any) { log = append(log, fmt.Sprintf(f, a...)) })
	}
	// The bell has no fault, and the other two fail with theirs.
	err := prove()
	if err == nil || !strings.HasPrefix(err.Error(), "1 thing not proved:\nr:bell has no fault") {
		t.Fatalf("%v\n%s", err, strings.Join(log, "\n"))
	}
	if err := os.WriteFile(checksPath(r.path), []byte(strings.Replace(roomChecks, "fault: [{call: light}]", "fault: [{call: ring}]", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prove(); err == nil || !strings.Contains(err.Error(), "r:lamp PASSES WITH ITS FAULT IN PLACE") {
		t.Fatalf("%v", err)
	}
}

func TestATargetIsWaitedForAndItsAbsenceIsAFailure(t *testing.T) {
	g := newGame()
	m := newMachine(g, "phone", "", "x.yaml", nil)
	m.session = AppSession{ID: "life-1"}
	ctx := context.Background()
	if _, err := m.target(ctx, "menu.quit"); !errors.As(err, new(errAbsent)) {
		t.Fatalf("a row of a sheet that is shut: %v", err)
	}
	g.sheet = "menu"
	if b, err := m.target(ctx, "menu.quit"); err != nil || b.centre() != (point{0.5, 0.175}) {
		t.Fatalf("%v, %v", b, err)
	}
	if b, err := m.target(ctx, "outside"); err != nil || b.y < 0.3 {
		t.Fatalf("outside the sheet is %v, %v", b, err)
	}
	g.sheet = "closing"
	if _, err := m.target(ctx, "menu.quit"); !errors.As(err, new(errAbsent)) {
		t.Fatalf("a row of a sheet on its way out: %v", err)
	}
	g.sheet = ""
	c, err := ParseChecks("c.yaml", []byte("steps:\n  aaa: {auto: [{tap: menu.gone}, {expect: room | .lamp}]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if out := m.run(ctx, c.Steps["aaa"], false); out.State != CheckBroken || out.failed().Seen != "menu.gone is not on the screen" {
		t.Fatalf("%+v", out)
	}
}

func TestWhatWasSeenIsTheClaimThatDidNotHold(t *testing.T) {
	fact := map[string]any{"top": "menu", "rows": []any{"a", "b"}, "n": 3.0}
	for filter, want := range map[string]string{
		`.top == "menu" and .n > 4`:                             ".n is 3",
		`.rows | length == 3`:                                   "length is 2",
		`.rows as $r | ($r | length) == 2 and $r[0] == "z"`:     `$r[0] is "a"`,
		`(.top == "menu") and (.rows | map(length) | add) == 9`: "(.rows | map(length) | add) is 2",
	} {
		c := &Check{}
		if err := c.compile(filter); err != nil {
			t.Fatal(err)
		}
		if looked, seen := c.seen(context.Background(), nil, fact, nil, nil); looked+" is "+seen != want {
			t.Errorf("%s: %s is %s, want %s", filter, looked, seen, want)
		}
	}
	if s := spoken(`["New Game",null]`); s != "New Game, nothing" {
		t.Errorf("spoken as %q", s)
	}
}
