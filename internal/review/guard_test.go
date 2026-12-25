// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// quickRoom is a room that gives an app little time to say its build.
func quickRoom(t *testing.T, checks string) *room {
	t.Helper()
	r := newRoom(t, checks)
	r.c.buildWait = 100 * time.Millisecond
	return r
}

// slowDoor waits a minute for the door, so that a pass can be caught in the
// middle of its first step.
var slowDoor = strings.Replace(roomChecks, "within: 300ms, say", "within: 1m, say", 1)

func (g *game) count(method string) (n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.calls {
		if c == method {
			n++
		}
	}
	return n
}

// The guard is the one way to a device: it carries nothing to a session or a
// device that is not one of the review's, whatever asks.
func TestTheGuardReachesOnlyTheReviewsDevices(t *testing.T) {
	g := newGame()
	r := newRig(t, roomList)
	r.start(StartOptions{})
	ctx := context.Background()
	link := &strangers{game: g}
	guard := r.c.guarded(link)
	if _, err := guard.Sessions(ctx, "com.example.game"); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"owners-phone", "never-listed"} {
		if _, err := guard.State(ctx, session); !errors.Is(err, errNotReviewed) {
			t.Errorf("%s state: %v", session, err)
		}
		if _, err := guard.Call(ctx, session, "audio_set_muted", map[string]any{"muted": false}); !errors.Is(err, errNotReviewed) {
			t.Errorf("%s call: %v", session, err)
		}
		if _, err := guard.Ask(ctx, "app_input", map[string]any{"session_id": session}, time.Second); !errors.Is(err, errNotReviewed) {
			t.Errorf("%s input: %v", session, err)
		}
	}
	for _, device := range []string{"", "labphone", "R5CT-owner"} {
		if _, err := guard.Ask(ctx, "launch_app", map[string]any{"device": device}, time.Second); !errors.Is(err, errNotReviewed) {
			t.Errorf("launch on %q: %v", device, err)
		}
	}
	// A pass is held to its own device.
	mine := guard.holding("phone")
	if _, err := mine.Ask(ctx, "launch_app", map[string]any{"device": "Tablet"}, time.Second); !errors.Is(err, errNotReviewed) {
		t.Errorf("a pass on the Phone launched on Tablet: %v", err)
	}
	if link.asked != 0 {
		t.Errorf("%d requests reached a device that is not the review's", link.asked)
	}
}

// strangers is a spyder with an app connected from a device the review does
// not name; it counts what gets through to it.
type strangers struct {
	*game
	asked int
}

func (s *strangers) Sessions(context.Context, string) ([]AppSession, error) {
	return []AppSession{{ID: "owners-phone", Device: "tailnet:owners-phone.t.ts.net", Bundle: "com.example.game", DialIn: true}}, nil
}
func (s *strangers) State(context.Context, string) (AppState, error) {
	s.asked++
	return AppState{}, nil
}
func (s *strangers) Call(context.Context, string, string, map[string]any) (AppState, error) {
	s.asked++
	return AppState{}, nil
}
func (s *strangers) Ask(context.Context, string, map[string]any, time.Duration) (any, error) {
	s.asked++
	return map[string]any{}, nil
}

func TestAGameThatCannotBeMutedIsNotPlayed(t *testing.T) {
	r := quickRoom(t, roomChecks)
	r.g.muteFails = true
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the pass gives up", r.logged("the machine pass cannot begin: the game could not be muted"))
	r.halt()
	if n := r.g.count("open") + r.g.count("reset") + r.g.count("light"); n != 0 {
		t.Errorf("%d methods were run on a game that could be heard: %v", n, r.g.calls)
	}
	if r.boxOf("door") != "[ ]" {
		t.Error("a step was ticked")
	}
	if p := r.c.passes["phone"]; p.State != PassEnded || p.Why != whyUnmuted {
		t.Errorf("the pass is %q, %q", p.State, p.Why)
	}
}

// Nothing lifts the mute, or speaks, while a pass has a device's sound: not
// the conductor's own loop, not status or check in another process.
func TestOnlyTheMachinePassLetsItsGameBeHeard(t *testing.T) {
	r := quickRoom(t, slowDoor)
	r.g.dialIn, r.g.stuck["open"] = true, true
	r.c.Arm()
	ctx := context.Background()
	link := r.c.guarded(r.g)
	if _, err := link.Sessions(ctx, "com.example.game"); err != nil {
		t.Fatal(err)
	}
	// Armed and conducted: the pass is about to begin.
	release, err := r.store.lockRun(r.c.run.ID, "com.example.game")
	if err != nil {
		t.Fatal(err)
	}
	s := AppSession{ID: r.g.id(), Device: "SERIAL-1", Phone: ownPhone, DialIn: true}
	if err := unmute(ctx, link, s); !errors.Is(err, errSoundHeld) {
		t.Errorf("unmute while armed: %v", err)
	}
	release()
	// Armed with nobody conducting: nothing else would ever lift it.
	if err := unmute(ctx, link, s); err != nil {
		t.Errorf("unmute with no conductor: %v", err)
	}
	r.g.do(func() { r.g.muted = true })

	r.conduct()
	r.g.until(t, "the first step", r.said("Checking 1/3"))
	// status, in another process: its own conductor and its own guard.
	other, err := Inspect(r.store, r.cfg, "com.example.game", func() time.Time { return r.now }, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	if got := other.Reach(ctx, r.g); strings.Contains(got, "may be silent") {
		t.Errorf("status says %q", got)
	}
	if _, err := CheckApp(ctx, r.g, r.cfg, Options{Facts: r.store}, "com.example.game"); err != nil {
		t.Fatal(err)
	}
	if err := Prove(ctx, r.g, r.cfg, Options{Facts: r.store}, "com.example.game", nil, func(string, ...any) {}); !errors.Is(err, errSoundHeld) {
		t.Errorf("prove under a pass: %v", err)
	}
	r.g.do(func() {
		if !r.g.muted {
			t.Error("the game could be heard during the pass")
		}
		r.g.door = "open"
		r.g.stuck["open"] = false
	})
	r.g.until(t, "the report", r.said("The machine passed 3 steps."))
	r.g.until(t, "the game is heard again", func() bool { return !r.g.muted })
	r.g.do(func() {
		if r.g.loud > 0 {
			t.Errorf("the game could be heard %d times during the pass", r.g.loud)
		}
	})
}

func TestAnAppThatWillNotSayItsBuildKeepsNoTickOfTheMachines(t *testing.T) {
	r := quickRoom(t, roomChecks)
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the report", r.said("The machine passed 3 steps."))
	r.g.do(func() { r.g.build = ""; r.g.life++ })
	r.g.until(t, "the ticks go", r.logged("does not say its build: 3 steps the machine did on the old one open again"))
	r.halt()
	if r.boxOf("door") != "[ ]" || r.boxOf("both") != "[ ]" {
		t.Error("a tick seen on an unknown build stands")
	}
	r.again()
	r.c.buildWait = 100 * time.Millisecond
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the pass gives up", r.logged("the machine pass cannot begin: the app's build could not be read"))
	r.halt()
	if r.boxOf("door") != "[ ]" {
		t.Error("a step passed on a build nobody knows")
	}
}

// --begin is armed before the app's build is known: on a new one the steps
// already done are done again.
func TestBeginDoesTheStepsAgainOnANewBuild(t *testing.T) {
	r := quickRoom(t, roomChecks)
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the report", r.said("The machine passed 3 steps."))
	r.halt()
	r.g.do(func() { r.g.build = "two"; r.g.life++ })
	r.again()
	if steps, again := r.c.Arm(); steps != 0 || again != 3 {
		t.Fatalf("armed %d, %d", steps, again)
	}
	r.conduct()
	r.g.until(t, "the second report", r.logged("on build \"two\""))
	r.g.until(t, "the ticks are back", func() bool {
		facts, err := r.store.Steps(1)
		return err == nil && facts["bell"]["phone"].Build == "two"
	})
}

// A given that does not hold says nothing was proved: what follows it took it
// for granted, and must not blame the app.
func TestAFailedGivenIsNotBlamedOnTheApp(t *testing.T) {
	c, err := ParseChecks("c.yaml", []byte(`steps:
  aaa:
    auto:
      - given: room | .door == "open"
      - {holds: room | .lamp, within: 100ms}
`))
	if err != nil {
		t.Fatal(err)
	}
	g := newGame()
	m := newMachine(g, "phone", "", "x.yaml", nil)
	m.session = AppSession{ID: "life-1"}
	if out := m.run(context.Background(), c.Steps["aaa"], false); out.State != CheckVoid || out.Checks[1].State != CheckWaiting {
		t.Errorf("%+v", out)
	}
}

func TestAStepWithNothingInItIsRefused(t *testing.T) {
	_, err := ParseChecks("c.yaml", []byte("steps:\n  aaa: {auto: []}\n  bbb: {expect: []}\n  ccc:\n    given: []\n    ask: is it so\n"))
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"c.yaml:2: auto has nothing in it", "c.yaml:3: expect has nothing in it", "c.yaml:5: given has nothing in it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("not said: %s\n%v", want, err)
		}
	}
}

func TestChecksForAnotherGameAreRefused(t *testing.T) {
	r := newRoom(t, strings.Replace(roomChecks, "app: com.example.game", "app: com.example.other", 1))
	if s := r.c.Status(); !strings.Contains(s, "these checks are for com.example.other, not com.example.game") {
		t.Errorf("status:\n%s", s)
	}
	// A lab or development build beside the store one is the same game.
	c := &Checks{App: "com.example.game"}
	if err := c.of("com.example.game.lab"); err != nil {
		t.Error(err)
	}
	if c.of("com.example.gamely") == nil {
		t.Error("another game's id passed for a build of this one")
	}
}

// A checks file saved in the middle of a pass, with a step the pass never
// read, neither stops it nor is run by it.
func TestAChecksFileSavedDuringAPassDoesNotChangeIt(t *testing.T) {
	r := quickRoom(t, slowDoor)
	r.g.stuck["open"] = true
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the first step", r.said("Checking 1/3"))
	more := slowDoor + "  look: {auto: [{holds: room | .lamp}]}\n"
	if err := os.WriteFile(checksPath(r.path), []byte(more), 0o644); err != nil {
		t.Fatal(err)
	}
	r.g.until(t, "the file is read", func() bool {
		r.c.mu.Lock()
		defer r.c.mu.Unlock()
		return r.c.checks.step("look") != nil
	})
	r.g.do(func() { r.g.door = "open" })
	r.g.until(t, "the report", r.said("The machine passed 3 steps."))
}

// Stopped before the app has answered at all, a pass ends: nothing was done,
// so nothing is asked of the app or written over.
func TestStoppedBeforeTheAppAnswersNothingIsDone(t *testing.T) {
	r := quickRoom(t, roomChecks)
	r.g.asleep = true
	r.c.Arm()
	r.conduct()
	r.g.until(t, "the pass begins", r.said("Checking"))
	r.halt()
	if len(r.g.calls) != 0 {
		t.Errorf("asked of the app: %v", r.g.calls)
	}
	if p := r.c.passes["phone"]; p.State != PassEnded || p.Why != whyStopped || p.Heard {
		t.Errorf("the pass is %+v", p)
	}
}

func TestProveStoppedOrBereftStillPutsTheAppBack(t *testing.T) {
	for name, set := range map[string]func(r *room, cancel func()) (done func() bool){
		"stopped": func(r *room, cancel func()) func() bool {
			r.g.stuck["open"] = true
			go func() {
				r.g.until(r.t, "the door is tried", func() bool { return len(r.g.calls) > 0 && r.g.calls[len(r.g.calls)-1] == "open" })
				cancel()
			}()
			return nil
		},
		"the app dies": func(r *room, cancel func()) func() bool { r.g.dies = "light"; return nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := quickRoom(t, slowDoor)
			r.g.muted = false // the game could be heard before prove
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "the app dies" {
				r.g.door = "open"
			}
			set(r, cancel)
			var told []string
			err := Prove(ctx, r.g, r.cfg, Options{Facts: r.store}, "com.example.game", nil, func(format string, a ...any) { told = append(told, fmt.Sprintf(format, a...)) })
			if err == nil {
				t.Fatal("no error")
			}
			if n := len(r.g.calls); n < 2 || r.g.calls[n-2] != "reset" || r.g.calls[n-1] != "audio_set_muted" || r.g.muted {
				t.Errorf("%v: left as it was: %v, muted %v, running %v", err, r.g.calls, r.g.muted, r.g.life > 0)
			}
			if ctx.Err() != nil && !slices.Contains(told, "review: the app is put back") {
				t.Errorf("a stopped prove does not say what became of the app: %q", told)
			}
		})
	}
}

// A verb that does not say whose it is, or says it in a way that cannot be
// read, goes nowhere.
func TestAVerbThatNamesNothingGoesNowhere(t *testing.T) {
	r := newRig(t, roomList)
	r.start(StartOptions{})
	ctx := context.Background()
	link := &recorder{game: newGame()}
	plain := r.c.guarded(link)
	if _, err := plain.Sessions(ctx, "com.example.game"); err != nil {
		t.Fatal(err)
	}
	call := func(more map[string]any) map[string]any {
		args := map[string]any{"session_id": "s"}
		maps.Copy(args, more)
		return args
	}
	for who, g := range map[string]*guard{"anybody": plain, "a pass": plain.holding("phone")} {
		for _, c := range []struct {
			verb string
			args map[string]any
		}{
			{"launch_app", map[string]any{}},
			{"launch_app", nil},
			{"app_call", map[string]any{"method": "audio_set_muted", "params": map[string]any{"muted": false}}},
			{"app_state", map[string]any{"session_id": 7}},
			{"app_state", map[string]any{"session_id": ""}},
			{"app_state", map[string]any{"session_id": nil}},
			{"launch_app", map[string]any{"device": ""}},
			{"launch_app", map[string]any{"device": []string{"Phone"}}},
			{"launch_app", map[string]any{"device": "Phone", "session_id": 7}},
			{"app_state", call(map[string]any{"device": "Tablet"})},
			{"app_call", call(nil)},
			{"app_call", call(map[string]any{"method": 7})},
			{"app_call", call(map[string]any{"method": "audio_set_muted", "params": map[string]string{"muted": "false"}})},
		} {
			if _, err := g.Ask(ctx, c.verb, c.args, time.Second); !errors.Is(err, errNotReviewed) {
				t.Errorf("%s: %s %v: %v", who, c.verb, c.args, err)
			}
		}
		if err := g.sounding(ctx, "", "audio_set_muted", map[string]any{"muted": false}, func(map[string]any) error {
			t.Errorf("%s: an unmute went to no device", who)
			return nil
		}); !errors.Is(err, errNotReviewed) {
			t.Errorf("%s: %v", who, err)
		}
	}
	if len(link.asked) != 0 {
		t.Errorf("sent: %v", link.asked)
	}
	for _, args := range []map[string]any{call(nil), {"device": "Phone"}, call(map[string]any{"device": "phone"})} {
		if _, err := plain.Ask(ctx, "app_state", args, time.Second); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// recorder is a spyder with one app on the Phone that keeps what it is sent.
type recorder struct {
	*game
	asked []map[string]any
	// named, when set, is told of each name that is looked up.
	named func(string)
	// knows, when set, is what spyder knows of its devices.
	knows phones
	// sent is told of each call to the app, while the call is on its way.
	sent func(method string, params map[string]any)
}

func (l *recorder) Sessions(context.Context, string) ([]AppSession, error) {
	return []AppSession{{ID: "s", Device: "SERIAL-1", Phone: ownPhone, Bundle: "com.example.game"}}, nil
}
func (l *recorder) Identify(ctx context.Context, name string) (Phone, error) {
	if l.named != nil {
		l.named(name)
	}
	if l.knows != nil {
		return l.knows.Identify(ctx, name)
	}
	return warm.Identify(ctx, name)
}
func (l *recorder) Ask(_ context.Context, _ string, args map[string]any, _ time.Duration) (any, error) {
	l.asked = append(l.asked, args)
	return map[string]any{}, nil
}
func (l *recorder) Call(_ context.Context, _, method string, params map[string]any) (AppState, error) {
	if l.sent != nil {
		l.sent(method, params)
	}
	return AppState{}, nil
}

// Words are sent with the sound in hand, as an unmute is: held for as long as
// they are on their way, waited for while somebody is only passing, and left
// out while a pass has it.
func TestWordsGoOnlyWithTheSound(t *testing.T) {
	r := newRoom(t, roomChecks)
	ctx := context.Background()
	said, free := "", false
	link := &recorder{game: newGame()}
	link.sent = func(_ string, params map[string]any) {
		said, _ = params["say"].(string)
		release, ok, err := r.store.lockSound(ownPhone)
		if err != nil {
			t.Error(err)
		}
		if free = ok; ok {
			release()
		}
	}
	g := r.c.guarded(link)
	if _, err := g.Sessions(ctx, "com.example.game"); err != nil {
		t.Fatal(err)
	}
	say := func(g *guard) {
		t.Helper()
		said, free = "not sent", false
		params := map[string]any{"say": "hello", "caption": "hello"}
		if _, err := g.Call(ctx, "s", "review_step", params); err != nil {
			t.Fatal(err)
		}
		if params["say"] != "hello" {
			t.Error("the caller's params were changed")
		}
	}

	say(g)
	if said != "hello" || free {
		t.Errorf("said %q, and the sound was free while it was on its way: %v", said, free)
	}

	// Another command has the sound for an instant, and lets go.
	release, err := g.takeSound(ctx, "phone")
	if err != nil {
		t.Fatal(err)
	}
	looks := 0
	link.named = func(name string) {
		// Each try for the sound asks once for the configured name.
		if name == "Phone" {
			if looks++; looks == 2 {
				release() // the words have been refused once and are waiting
			}
		}
	}
	say(g)
	if said != "hello" || looks < 2 {
		t.Errorf("words that met a passing holder: said %q after %d looks", said, looks)
	}
	link.named = nil

	// A pass has it: no words, and no wait for them.
	r.c.Arm()
	running, err := r.store.lockRun(r.c.run.ID, "com.example.game")
	if err != nil {
		t.Fatal(err)
	}
	defer running()
	say(g)
	if said != "" {
		t.Errorf("said %q over a pass", said)
	}
	// The pass's own words are its own affair.
	say(g.holding("phone"))
	if said != "hello" {
		t.Errorf("the pass said %q", said)
	}
}

// A pass that is stopped while it mutes the app starts no step.
func TestAPassStoppedWhileMutingStartsNoStep(t *testing.T) {
	r := quickRoom(t, roomChecks)
	mutes := 0
	r.g.muting = func() {
		if mutes++; mutes == 2 { // the one before the first step
			r.stop()
		}
	}
	r.c.Arm()
	r.conduct()
	<-r.done
	if n := r.g.count("open") + r.g.count("light") + r.g.count("ring"); mutes < 2 || n != 0 {
		t.Errorf("%d methods of a step were run after the stop (%d mutes): %v", n, mutes, r.g.calls)
	}
}

// A list that is there and empty is somebody meaning to say something.
func TestChecksRefuseEmptyListsAndScriptsThatTouchTheSound(t *testing.T) {
	_, err := ParseChecks("c.yaml", []byte(`app: com.example.game
restore: []
scenes:
  none: []
steps:
  aaa: {needs: []}
  bbb: {arrange: [], ask: well}
  ccc: {fault: [], auto: [{holds: "room | true"}]}
  ddd: {auto: []}
  eee: {expect: []}
  fff: {auto: [{call: audio_set_muted, with: {muted: false}}, {expect: "room | true"}]}
  ggg: {arrange: [{call: review_step, with: {say: hello}}], ask: well}
`))
	if err == nil {
		t.Fatal("all of it was accepted")
	}
	for _, want := range []string{
		"c.yaml:2: restore has nothing", "c.yaml:4: none has nothing", "c.yaml:6: needs has nothing",
		"c.yaml:7: arrange has nothing", "c.yaml:8: fault has nothing", "c.yaml:9: auto has nothing",
		"c.yaml:10: expect has nothing", "c.yaml:11: audio_set_muted is the review's", "c.yaml:12: review_step is the review's",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in:\n%v", want, err)
		}
	}
}
