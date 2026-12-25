// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// served is a review directory and the daemon's side of it, over a game.
type served struct {
	t    *testing.T
	dir  string
	list string
	g    *game
	s    *Service
	stop func()

	mu     sync.Mutex
	events []string
}

// serve makes a review directory for the room, and a service that conducts it.
func serve(t *testing.T) *served {
	t.Helper()
	d := &served{t: t, dir: t.TempDir(), g: newGame()}
	d.list = filepath.Join(d.dir, "checklist.md")
	d.write(d.list, roomList)
	d.write(checksPath(d.list), roomChecks)
	raw, _ := json.Marshal(map[string]any{
		"devices":    []map[string]string{{"name": "Phone", "spyder": "Phone"}, {"name": "tablet", "spyder": "Tablet"}},
		"checklists": map[string]string{theApp: d.list},
	})
	d.write(filepath.Join(d.dir, ConfigFile), string(raw))
	d.up(d.g)
	return d
}

func (d *served) write(path, text string) {
	d.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		d.t.Fatal(err)
	}
}

// up starts a service on the directory, as a daemon does.
func (d *served) up(link Link) {
	d.t.Helper()
	s, err := OpenService(&ServiceArgs{Dir: d.dir, Link: link, Conduct: true,
		Logf: func(f string, a ...any) { (&room{g: d.g}).note(f, a...) },
		Event: func(name string, _ map[string]string) {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.events = append(d.events, name)
		}})
	if err != nil {
		d.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	d.s = s
	d.stop = sync.OnceFunc(func() { cancel(); <-done; s.Close() })
	d.t.Cleanup(d.stop)
}

func (d *served) must(out string, err error) string {
	d.t.Helper()
	if err != nil {
		d.t.Fatal(err)
	}
	return out
}

func (d *served) start(a StartArgs) string {
	d.t.Helper()
	a.App = theApp
	return d.must(d.s.Start(&a))
}

func (d *served) shows(part string) {
	d.t.Helper()
	d.g.until(d.t, "the pill says "+part, (&room{g: d.g}).said(part))
}

// phone is how the run's phone now stands.
func (d *served) phone() DeviceView {
	d.t.Helper()
	v, err := d.s.Read(theApp, 0)
	if err != nil {
		d.t.Fatal(err)
	}
	for _, dv := range v.Devices {
		if dv.Name == "phone" {
			return dv
		}
	}
	d.t.Fatalf("the phone is not in the run: %+v", v)
	return DeviceView{}
}

// A run started on the daemon is conducted by it, goes on in the next daemon
// where it was, and is readable once it is closed.
func TestTheDaemonConductsARunFromStartToClose(t *testing.T) {
	d := serve(t)
	if out := d.start(StartArgs{Begin: true}); !strings.Contains(out, "3 steps") {
		t.Errorf("start says %q", out)
	}
	d.shows("3 passed")
	if _, err := d.s.Start(&StartArgs{App: theApp}); err == nil || !strings.Contains(err.Error(), "still open") {
		t.Errorf("a second run: %v", err)
	}
	if v := d.phone(); v.State != StateReport || !v.Connected || v.Machine == nil || v.Machine.Passed != 3 || v.Left != 1 {
		t.Errorf("%+v %+v", v, v.Machine)
	}

	d.stop()
	d.g.do(func() { d.g.shown = nil })
	d.up(d.g)
	d.shows("3 passed")
	if v := d.phone(); v.Machine.Passed != 3 {
		t.Errorf("the next daemon forgot what the machine saw: %+v", v.Machine)
	}
	if out := d.must(d.s.Status(context.Background(), theApp)); strings.Contains(out, "NOT CONDUCTED") || !strings.Contains(out, "app connected on phone") {
		t.Errorf("status says %q", out)
	}

	d.must(d.s.CloseRun(theApp))
	if d.g.pill != "" {
		t.Errorf("a closed run left its pill up: %q", d.g.pill)
	}
	v, err := d.s.Read(theApp, 1)
	if err != nil || v.ClosedAt == 0 || len(v.Steps) != 5 || v.Steps[0].On["phone"].Verdict != VerdictPassed || len(v.Steps[0].On["phone"].Checks) == 0 {
		t.Errorf("%v %+v", err, v)
	}
	if _, err := d.s.Status(context.Background(), theApp); err == nil || !strings.Contains(err.Error(), "no open run") {
		t.Errorf("status of a closed run: %v", err)
	}
	d.g.do(func() {}) // events are told from their own goroutines
	d.mu.Lock()
	defer d.mu.Unlock()
	if got := strings.Join(d.events, " "); !strings.HasPrefix(got, "review.started") || !strings.Contains(got, "review.completed") {
		t.Errorf("events: %s", got)
	}
}

// A reader of the feed is answered when something changes, with how things
// stand, and at once when what it has is another daemon's.
func TestTheFeedIsStateAndWaitsForAChange(t *testing.T) {
	d := serve(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	f, err := d.s.Watch(ctx, "", 0)
	if err != nil || len(f.Runs) != 0 {
		t.Fatal(err, f)
	}
	next := make(chan *Feed, 1)
	go func() { g, _ := d.s.Watch(ctx, f.Epoch, f.N); next <- g }()
	d.start(StartArgs{})
	if f = <-next; f == nil || len(f.Runs) != 1 || f.Runs[0].App != theApp || f.Runs[0].Steps != nil {
		t.Fatalf("%+v", f)
	}
	for ctx.Err() == nil && !f.Runs[0].Devices[0].Connected {
		if f, err = d.s.Watch(ctx, f.Epoch, f.N); err != nil {
			t.Fatal(err)
		}
	}
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if g, err := d.s.Watch(short, "another daemon's", f.N); err != nil || g.Epoch != f.Epoch || short.Err() != nil {
		t.Errorf("a number from another daemon was waited on: %v %+v", err, g)
	}
}

// From elsewhere a walk can be moved and never a step passed, and a press
// sent twice is pressed once.
func TestAPressFromElsewhereNeverPassesAStep(t *testing.T) {
	d := serve(t)
	d.start(StartArgs{Quiet: true})
	d.shows("Review")
	press := func(button, id string) (string, error) { return d.s.Press(theApp, 0, "Phone", button, id) }
	if _, err := press("next", "p0"); !errors.Is(err, ErrNext) {
		t.Errorf("next: %v", err)
	}
	d.must(press("skip", "p1"))
	if v := d.phone(); v.State != StateIdle || v.Skipped != 0 {
		t.Errorf("a press began a walk that its reviewer had not: %+v", v)
	}
	// The reviewer begins; the machine has the app first, and gives it back.
	d.g.do(func() { d.g.taps++ })
	d.shows("3 passed")
	d.g.until(t, "the report", func() bool { return !strings.Contains(d.g.pill, "Checking") && d.g.pill != "" })
	d.must(press("skip", "p2")) // off the report, to the step
	before := d.phone()
	if before.State != StateWalking && before.State != StateDone {
		t.Fatalf("%+v", before)
	}
	d.must(press("skip", "p3"))
	d.must(press("skip", "p3"))
	v := d.phone()
	if v.Passed != 0 || v.Skipped != 1 {
		t.Errorf("%+v", v)
	}
	for _, bad := range [][2]string{{"explode", "p4"}, {"back", ""}} {
		if _, err := press(bad[0], bad[1]); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	d.shows(v.Pill)
}

// faulty is a link that breaks the conductor the first time it is used.
type faulty struct {
	*game
	once sync.Once
}

func (f *faulty) State(ctx context.Context, s string) (AppState, error) {
	f.once.Do(func() { panic("a fault") })
	return f.game.State(ctx, s)
}

// A fault in a conductor ends neither the daemon nor the run: it is said, and
// the run is taken up again.
func TestAFaultInAConductorIsSaidAndTheRunGoesOn(t *testing.T) {
	d := serve(t)
	d.stop()
	d.up(&faulty{game: d.g})
	d.start(StartArgs{})
	log := (&room{g: d.g}).logged
	d.g.until(t, "the fault is logged", log("is not being conducted: review: a fault in the conductor: a fault"))
	if out := d.must(d.s.Status(context.Background(), theApp)); !strings.Contains(out, "a fault in the conductor") && !strings.Contains(out, "app connected") {
		t.Errorf("status says %q", out)
	}
	d.shows("Review")
}

// A checklist that cannot be read keeps the run open, is named in status and
// in the feed, and is all that is wrong: once it is back, so is the pill.
func TestARunWhoseChecklistIsGoneSaysSoAndRecovers(t *testing.T) {
	d := serve(t)
	d.start(StartArgs{})
	d.shows("Review")
	d.stop()
	aside := d.list + ".aside"
	if err := os.Rename(d.list, aside); err != nil {
		t.Fatal(err)
	}
	d.up(d.g)
	d.g.until(t, "it is said", (&room{g: d.g}).logged("is not being conducted"))
	if out := d.must(d.s.Status(context.Background(), theApp)); !strings.Contains(out, "NOT CONDUCTED") || !strings.Contains(out, d.list) {
		t.Errorf("status says %q", out)
	}
	f, err := d.s.Watch(context.Background(), "", 0)
	if err != nil || len(f.Runs) != 1 || !strings.Contains(f.Runs[0].Problem, "not being conducted") {
		t.Errorf("%v %+v", err, f)
	}
	d.g.do(func() { d.g.shown = nil })
	if err := os.Rename(aside, d.list); err != nil {
		t.Fatal(err)
	}
	d.shows("Review")
}

// ownersDevices is a spyder with the reviewer's own phone and tablet
// connected, running the app. Anything asked of either is kept.
type ownersDevices struct {
	mu     sync.Mutex
	looks  int
	looked chan struct{}
	asked  []string
}

func (o *ownersDevices) Sessions(context.Context, string) ([]AppSession, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.looks++; o.looks == 3 {
		close(o.looked)
	}
	return []AppSession{
		{ID: "phone", Device: "tailnet:phone-node.t.ts.net", Phone: ownPhone, Bundle: theApp + ".dev", DialIn: true},
		{ID: "pad", Device: "UDID-1", Phone: tablet, Bundle: theApp + ".dev"},
	}, nil
}

func (o *ownersDevices) note(what string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.asked = append(o.asked, what)
}

func (o *ownersDevices) Identify(ctx context.Context, name string) (Phone, error) {
	return warm.Identify(ctx, name)
}
func (o *ownersDevices) Personal(p Phone) bool { return p != labPhone }
func (o *ownersDevices) Use(_ context.Context, p Phone) (Use, error) {
	o.note("use " + p.ID)
	return Use{}, nil
}
func (o *ownersDevices) Ready(context.Context) error { return nil }
func (o *ownersDevices) State(_ context.Context, s string) (AppState, error) {
	o.note("state " + s)
	return AppState{Boot: "b"}, nil
}
func (o *ownersDevices) Call(_ context.Context, s, method string, _ map[string]any) (AppState, error) {
	o.note(method + " " + s)
	return AppState{}, nil
}
func (o *ownersDevices) Ask(_ context.Context, verb string, _ map[string]any, _ time.Duration) (any, error) {
	o.note(verb)
	return map[string]any{}, nil
}

// A run that names a lab device in place of the reviewer's reaches neither
// their phone nor their tablet, though both are connected with the app open:
// not to run the pass, not to check, not for status, not at its close.
func TestAStandInNeverReachesTheReviewersOwnDevices(t *testing.T) {
	for _, name := range []string{"phone", "Phone", "lab"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := serve(t)
			d.stop()
			o := &ownersDevices{looked: make(chan struct{})}
			d.up(o)
			standIn := map[string]string{name: "LabPhone"}
			d.start(StartArgs{Begin: true, Devices: standIn})
			select {
			case <-o.looked:
			case <-time.After(time.Minute):
				t.Fatal("the conductor never looked")
			}
			ctx := context.Background()
			if got := d.must(d.s.Status(ctx, theApp)); !strings.Contains(got, "not one of the review's devices") {
				t.Errorf("status says %q", got)
			}
			if got := d.must(d.s.Check(ctx, theApp, "", standIn)); !strings.Contains(got, "NOT HELD AGAINST THE APP") {
				t.Errorf("check says %q", got)
			}
			if _, err := d.s.Prove(ctx, &ProveArgs{App: theApp, Device: name, Spyder: "LabPhone"}); err == nil {
				t.Error("prove found an app on a lab phone that has none")
			}
			if _, err := d.s.Look(ctx, theApp, 0, "phone", ""); err == nil {
				t.Error("a picture was taken of an app on the reviewer's own phone")
			}
			d.must(d.s.CloseRun(theApp))
			o.mu.Lock()
			defer o.mu.Unlock()
			if len(o.asked) != 0 {
				t.Errorf("the reviewer's devices were asked: %v", o.asked)
			}
		})
	}
}

// Prove breaks the app on purpose, so it is told its phone each time.
func TestProveNeedsItsPhoneNamed(t *testing.T) {
	d := serve(t)
	if _, err := d.s.Prove(context.Background(), &ProveArgs{App: theApp}); err == nil || !strings.Contains(err.Error(), "needs the lab phone") {
		t.Errorf("%v", err)
	}
}

func TestTheConfigurationIsReadStrictly(t *testing.T) {
	d := serve(t)
	path := filepath.Join(d.dir, ConfigFile)
	for text, want := range map[string]string{
		`{"device":[]}`: "unknown field",
		`{"devices":[{"name":"a"},{"name":"A"}]}`:      "a name of its own",
		`{"devices":[{"name":"a","spyder":"x"}]}`:      "no checklist is configured",
		`{"checklists":{"com.example.game":"/x"}}`:     "no devices are configured",
		`{"devices":[{"spyder":"x"}],"checklists":{}}`: "a name of its own",
	} {
		d.write(path, text)
		if _, err := d.s.Start(&StartArgs{App: theApp}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", text, err)
		}
	}
	d.write(path, `{"devices":[{"name":"a","spyder":"x"}],"checklists":{"com.example.game":"~/list.md"}}`)
	for _, bad := range []map[string]string{{"../x": "LabPhone"}, {"a/b": "LabPhone"}, {"": "LabPhone"}, {"b": "One", "B": "Two"}} {
		if cfg, err := d.s.config(bad); err == nil {
			t.Errorf("%v was taken: %+v", bad, cfg.Devices)
		}
	}
	cfg, err := d.s.config(nil)
	if home, _ := os.UserHomeDir(); err != nil || cfg.Checklists[theApp] != filepath.Join(home, "list.md") {
		t.Errorf("%v %+v", err, cfg)
	}
}

// A device name that means nothing is said in status: it looks the same as an
// app that has not been opened.
func TestStatusNamesADeviceSpyderDoesNotKnow(t *testing.T) {
	d := serve(t)
	d.start(StartArgs{Devices: map[string]string{"phone": "Fone"}})
	if out := d.must(d.s.Status(context.Background(), theApp)); !strings.Contains(out, `Phone cannot be told apart now`) || !strings.Contains(out, `"Fone"`) {
		t.Errorf("status says %q", out)
	}
}

// A fault in the conductor's own loop ends the pass that is under way, and so
// the conductor: it does not wait for ever for a worker nobody stops.
func TestAFaultWhileAPassWorksDoesNotHang(t *testing.T) {
	r := quickRoom(t, slowDoor)
	r.g.stuck["open"] = true
	link := &brittle{game: r.g}
	r.c.Arm()
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		done <- r.c.Conduct(context.Background(), link)
	}()
	r.g.until(t, "the pass is in its step", func() bool { return r.g.door == "open" || slices.Contains(r.g.calls, "open") })
	link.broken.Store(true)
	select {
	case p := <-done:
		if p != "a fault" {
			t.Errorf("ended with %v", p)
		}
	case <-time.After(patience):
		t.Fatal("the conductor hangs")
	}
}

// brittle is a link whose list of sessions breaks when told to.
type brittle struct {
	*game
	broken atomic.Bool
}

func (b *brittle) Sessions(ctx context.Context, app string) ([]AppSession, error) {
	if b.broken.Load() {
		panic("a fault")
	}
	return b.game.Sessions(ctx, app)
}

// A checks file that breaks is told to a reader who waits, once, and so is
// its mending; a daemon that is stopping answers no reader as if it were not.
func TestAReaderIsToldOfAFileThatBreaks(t *testing.T) {
	d := serve(t)
	d.start(StartArgs{})
	d.shows("Review")
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	f, err := d.s.Watch(ctx, "", 0)
	until := func(what string, ok func(problem string) bool) {
		t.Helper()
		for err == nil && ctx.Err() == nil && !ok(f.Runs[0].Problem) {
			f, err = d.s.Watch(ctx, f.Epoch, f.N)
		}
		if err != nil || ctx.Err() != nil {
			t.Fatalf("never told: %s: %v", what, err)
		}
	}
	d.write(checksPath(d.list), "steps: [")
	until("it broke", func(p string) bool { return strings.Contains(p, "checks not loaded") })
	quiet, stop := context.WithTimeout(ctx, 3*pollEvery)
	defer stop()
	for quiet.Err() == nil {
		was := f.N
		if f, err = d.s.Watch(quiet, f.Epoch, was); err != nil {
			t.Fatal(err)
		}
		if f.N > was+1 {
			t.Fatalf("told again and again: %d, then %d", was, f.N)
		}
	}
	d.write(checksPath(d.list), roomChecks)
	until("it is mended", func(p string) bool { return p == "" })
	d.stop()
	if _, err := d.s.Watch(ctx, "", 0); !errors.Is(err, errStopping) {
		t.Errorf("a stopping daemon says %v", err)
	}
}
