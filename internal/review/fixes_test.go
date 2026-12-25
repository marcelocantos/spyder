// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A step added while the command was stopped gets its id written to the
// file when the run resumes, like Start and reload do: its verdicts are
// recorded under that id, so it must be on disk for the next resume.
func TestResumeWritesTheIdsItStamps(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	edited := strings.Replace(r.file(), "- [ ] **Phone:** Tap the gear", "- [ ] **Phone:** A new step → shown\n- [ ] **Phone:** Tap the gear", 1)
	if err := os.WriteFile(r.path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Resume(r.store, r.cfg, "com.example.game", time.Now, r.logf)
	if err != nil {
		t.Fatal(err)
	}
	onDisk, err := ReadChecklist(r.path)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, s := range onDisk.Steps {
		if strings.Contains(s.Text, "A new step") {
			id = s.ID
		}
	}
	if id == "" {
		t.Fatalf("the new step has no id in the file:\n%s", r.file())
	}
	if c.list.Step(id) == nil || c.facts[id]["phone"].Verdict != VerdictNone {
		t.Fatalf("the conductor does not know the step by the id on disk (%q)", id)
	}
	// The verdict given now is found again by the next resume.
	c.Tap("phone", "begin")
	c.Tap("phone", "next")
	c.Release() // one conductor at a time holds the run
	c2, err := Resume(r.store, r.cfg, "com.example.game", time.Now, r.logf)
	if err != nil {
		t.Fatal(err)
	}
	if c2.facts[id]["phone"].Verdict == "" {
		t.Fatal("the next resume lost the step's row")
	}
}

// land makes another writer's save arrive once, in the gap between this
// writer's last look at the file and its rename.
func land(t *testing.T, edit func(string) string) {
	t.Helper()
	var once sync.Once
	beforePublish = func(path string) {
		once.Do(func() {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Error(err)
				return
			}
			if err := os.WriteFile(path, []byte(edit(string(raw))), 0o644); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(func() { beforePublish = nil })
}

func TestATickDoesNotOverwriteASaveThatLandsBeforeTheRename(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	r.c.Tap("phone", "next") // at aaa
	land(t, func(s string) string {
		return strings.Replace(s, "Install the build on the Phone.", "Install the build on the Phone. EDITED BY HAND", 1)
	})
	r.c.Tap("phone", "next") // leaves aaa: the tick is written
	if !strings.Contains(r.file(), "EDITED BY HAND") {
		t.Fatal("the other writer's save was replaced by older text")
	}
	if r.boxOf("aaa") != "[x]" {
		t.Fatalf("the tick was not applied to the new text:\n%s", r.file())
	}
	if p := r.c.Problem(); p != "" {
		t.Fatalf("problem %q", p)
	}
}

func TestAHandTickThatLandsBeforeTheRenameIsKeptAndRead(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	r.c.Tap("phone", "next")
	land(t, func(s string) string {
		return strings.Replace(s, "- [ ] **Phone:** Tap the gear", "- [x] **Phone:** Tap the gear", 1)
	})
	r.c.Tap("phone", "next")
	if r.boxOf("aaa") != "[x]" || r.boxOf("bbb") != "[x]" {
		t.Fatalf("both ticks stand:\n%s", r.file())
	}
	if r.c.facts["bbb"]["phone"].Verdict != VerdictPassed {
		t.Fatal("the hand tick was not read as passed")
	}
}

func TestStampingDoesNotOverwriteASaveThatLandsBeforeTheRename(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	// An editor adds a step with no id; the conductor stamps it on its next
	// look, and an editor saves another line in the same moment.
	edited := strings.Replace(r.file(), "- [ ] **Phone:** Tap the gear", "- [ ] **Phone:** A new step → shown\n- [ ] **Phone:** Tap the gear", 1)
	if err := os.WriteFile(r.path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	land(t, func(s string) string { return strings.Replace(s, "# Small Game", "# Small Game (retitled)", 1) })
	r.c.Sync()
	got := r.file()
	if !strings.Contains(got, "retitled") {
		t.Fatalf("the other writer's save was replaced:\n%s", got)
	}
	list, err := ReadChecklist(r.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list.Steps {
		if s.ID == "" {
			t.Fatalf("step %q still has no id", s.Text)
		}
	}
}

func TestCheckDoesNotOverwriteASaveThatLandsBeforeTheRename(t *testing.T) {
	r := newRig(t, strings.Replace(sample, " <!-- r:aaa -->", "", 1))
	land(t, func(s string) string { return strings.Replace(s, "# Small Game", "# Small Game (retitled)", 1) })
	if _, err := CheckList(r.cfg, "com.example.game"); err != nil {
		t.Fatal(err)
	}
	got := r.file()
	if !strings.Contains(got, "retitled") || !strings.Contains(got, "Open the game → the title shows (N12: a code note) <!-- r:") {
		t.Fatalf("Check lost the other save or the id:\n%s", got)
	}
}

func TestWriteRefusesAFileThatChanged(t *testing.T) {
	r := newRig(t, sample)
	list, err := ReadChecklist(r.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.path, []byte(sample+"\nmore\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	list.SetBox("aaa", true)
	if err := list.Write(); !errors.Is(err, ErrChanged) {
		t.Fatalf("Write over a changed file = %v, want ErrChanged", err)
	}
	if !strings.HasSuffix(r.file(), "more\n") {
		t.Fatal("the file was written anyway")
	}
	if _, err := os.Stat(r.path + ".review-tmp"); err == nil {
		t.Fatal("the sibling file was left behind")
	}
}

func TestAnUnclosedFenceIsAParseError(t *testing.T) {
	text := sample + "\n```\n- [ ] **Phone:** Hidden in code → nothing <!-- r:zzz -->\n"
	_, err := ParseChecklist("x.md", []byte(text))
	var pe *ParseError
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "never closed") {
		t.Fatalf("err = %v", err)
	}
	if want := strings.Count(sample, "\n") + 2; pe.Line != want {
		t.Fatalf("the error names line %d, want the fence's line %d", pe.Line, want)
	}
	// A closed fence is fine.
	if _, err := ParseChecklist("x.md", []byte(sample+"\n```\ncode\n```\n")); err != nil {
		t.Fatal(err)
	}
	// And a run is not started on one.
	r := newRig(t, text)
	if _, _, err := Start(r.store, r.cfg, StartOptions{App: "com.example.game"}, time.Now, r.logf); err == nil {
		t.Fatal("a run started on an unclosed fence")
	}
}

const twoSame = `# Game: review

## Same title

First section's words.

- [ ] **Phone:** One → shown <!-- r:aaa -->

## Same title

Second section's words.

- [ ] **Phone:** Two → shown <!-- r:bbb -->
`

func TestTwoSectionsWithOneTitleAreEachHeard(t *testing.T) {
	r := newRig(t, twoSame)
	r.start(StartOptions{})
	show := r.c.Tap("phone", "begin")
	wantSay(t, show, "First section's words.")
	show = r.c.Tap("phone", "next") // the first intro is heard; step one
	if show.Step != "aaa" {
		t.Fatalf("after the intro: %+v", show)
	}
	show = r.c.Tap("phone", "next") // leaves one; the second section's words
	wantSay(t, show, "Second section's words.")
	show = r.c.Tap("phone", "next")
	if show.Step != "bbb" {
		t.Fatalf("after the second intro: %+v", show)
	}
}

// The same two sections without opening words: each one's heading is said
// before its first step.
const twoSameBare = `# Game: review

## Same title

- [ ] **Phone:** One → shown <!-- r:aaa -->

## Same title

- [ ] **Phone:** Two → shown <!-- r:bbb -->
`

func TestTwoSectionsWithOneTitleAndNoProseAreEachHeard(t *testing.T) {
	r := newRig(t, twoSameBare)
	r.start(StartOptions{})
	show := r.c.Tap("phone", "begin")
	if show.Step != "aaa" || !strings.Contains(show.Say, "Same title") {
		t.Fatalf("the first section's heading is not said: %+v", show)
	}
	show = r.c.Tap("phone", "next")
	if show.Step != "bbb" || !strings.Contains(show.Say, "Same title") {
		t.Fatalf("the second section's heading is not said: %+v", show)
	}
	// Said once: coming back to it does not say it again.
	show = r.c.Tap("phone", "back")
	if show.Step != "aaa" || strings.Contains(show.Say, "Same title") {
		t.Fatalf("a heading already heard is said again: %+v", show)
	}
}

// Every "said once" key comes from one function, and no two spoken items
// share one: sections that share a title, titles that differ only by the
// characters the list is made of, and one section's intro, heading and
// by-hand group.
func TestHeardKeysAreUnique(t *testing.T) {
	r := newRig(t, `# Game: review

## A, B

- [ ] **Phone:** One → shown <!-- r:aaa -->

## A B

- [ ] **Phone:** Two → shown <!-- r:bbb -->

## A B

- [ ] **Phone:** Three → shown <!-- r:ccc -->

## A B#2

- [ ] **Phone:** Four → shown <!-- r:ddd -->
- [ ] **By hand:** Five → shown <!-- r:eee -->
`)
	r.start(StartOptions{})
	seen := map[string]string{}
	for _, id := range []string{"aaa", "bbb", "ccc", "ddd"} {
		step := r.c.list.Step(id)
		for _, prefix := range []string{heardIntro, heardHeading} {
			key := r.c.heardKeyOf(prefix, step)
			if strings.Contains(key[2:], ",") {
				t.Errorf("key %q holds a separator", key)
			}
			if other, dup := seen[key]; dup {
				t.Errorf("key %q names both %s and %s/%s", key, other, prefix, id)
			}
			seen[key] = prefix + "/" + id
		}
	}
	if len(seen) != 8 {
		t.Fatalf("keys: %v", seen)
	}
}

// What the real HostLink does with its device list, with a stand-in for
// spyder's verbs under it: fakeLink has no cache, so it cannot say.
type fakeSpyder struct {
	mu      sync.Mutex
	devices []map[string]string
	fail    bool
	asked   atomic.Int64
	hold    chan struct{} // when set, an ask waits for it
}

func (f *fakeSpyder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/api/v1/devices" {
		http.NotFound(w, req)
		return
	}
	f.asked.Add(1)
	f.mu.Lock()
	hold, fail := f.hold, f.fail
	devs := append([]map[string]string(nil), f.devices...)
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if fail {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	var text strings.Builder
	text.WriteString("[")
	for i, d := range devs {
		if i > 0 {
			text.WriteString(",")
		}
		fmt.Fprintf(&text, `{"uuid":%q,"name":%q,"alias":%q,"model":%q}`, d["uuid"], d["name"], d["alias"], d["model"])
	}
	text.WriteString("]")
	fmt.Fprintf(w, `{"content":[{"type":"text","text":%q}]}`, text.String())
}

func newHostLinkUnderTest(f *fakeSpyder) (*HostLink, *time.Time) {
	l := linkTo(f, nil) // an inventory that holds nothing
	clock := time.Unix(1_800_000_000, 0)
	l.now = func() time.Time { return clock }
	return l, &clock
}

func (f *fakeSpyder) list(devs ...map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.devices = devs
}

func row1(uuid, name, model string) map[string]string {
	return map[string]string{"uuid": uuid, "name": name, "model": model}
}

// A device configured by its model is one phone while one of that model is
// connected, by the same identity as under any other name, and none while two
// are.
func TestAModelNamesAPhoneOnlyWhileItIsTheOnlyOne(t *testing.T) {
	f := &fakeSpyder{}
	f.list(row1("SERIAL-1", "one", "Z Phone"), row1("SERIAL-2", "two", "Other"))
	l, clock := newHostLinkUnderTest(f)
	ctx := context.Background()
	for _, name := range []string{"z phone", "ONE", "SERIAL-1"} {
		if p, err := l.Identify(ctx, name); err != nil || p != ownPhone {
			t.Errorf("%s is %v, %v", name, p, err)
		}
	}
	f.list(row1("SERIAL-1", "one", "Z Phone"), row1("SERIAL-2", "two", "Z Phone"))
	*clock = clock.Add(namesTTL + time.Second)
	if p, err := l.Identify(ctx, "Z Phone"); !errors.Is(err, ErrUnpinned) {
		t.Errorf("a model two phones have is %v, %v", p, err)
	}
	if p, err := l.Identify(ctx, "one"); err != nil || p != ownPhone {
		t.Errorf("its own name is %v, %v", p, err)
	}
}

func TestTheDeviceListIsAskedForSparingly(t *testing.T) {
	f := &fakeSpyder{}
	f.list(row1("SERIAL-1", "phone", ""))
	l, clock := newHostLinkUnderTest(f)
	ctx := context.Background()
	asks := func(want int64, what string) {
		t.Helper()
		if got := f.asked.Load(); got != want {
			t.Fatalf("%s: asked %d times, want %d", what, got, want)
		}
	}
	l.Identify(ctx, "phone")
	l.Identify(ctx, "tablet")
	l.Identify(ctx, "tablet")
	asks(1, "an unlisted name, asked again at once")
	*clock = clock.Add(namesRetry + time.Second)
	l.Identify(ctx, "phone")
	asks(1, "a listed name")
	f.list(row1("SERIAL-1", "phone", ""), row1("SERIAL-9", "tablet", ""))
	if p, err := l.Identify(ctx, "tablet"); err != nil || p.ID != "SERIAL-9" {
		t.Fatalf("the tablet once it is listed: %v, %v", p, err)
	}
	asks(2, "an unlisted name, later")

	// A list that cannot be read leaves the one that was, and not for ever:
	// by then a name on it might be two phones'.
	f.mu.Lock()
	f.fail = true
	f.mu.Unlock()
	*clock = clock.Add(namesTTL + time.Second)
	if _, err := l.Identify(ctx, "phone"); err != nil {
		t.Errorf("a list that could not be read once lost the phone: %v", err)
	}
	asks(3, "an expired list")
	l.Identify(ctx, "phone")
	asks(3, "a list that cannot be read, asked again at once")
	*clock = clock.Add(namesRetry + time.Second)
	if _, err := l.Identify(ctx, "phone"); !errors.Is(err, ErrUnpinned) {
		t.Errorf("an old list still pins the phone: %v", err)
	}
}

// Spyder's slow device list does not hold the lock: another lookup answers
// at once from what is known.
func TestTheLinkDoesNotHoldItsLockAcrossTheSlowCall(t *testing.T) {
	f := &fakeSpyder{hold: make(chan struct{})}
	f.list(row1("SERIAL-1", "phone", ""))
	l, _ := newHostLinkUnderTest(f)
	ctx := context.Background()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := l.Identify(ctx, "phone"); first <- err }()
	for f.asked.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	go func() { _, err := l.Identify(ctx, "tablet"); second <- err }()
	select {
	case err := <-second:
		if err == nil {
			t.Fatal("a name nobody listed was found")
		}
	case <-time.After(patience):
		t.Fatal("a lookup waits behind spyder's slow device list")
	}
	close(f.hold)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

// An app that does not answer is waited for no longer than was asked, and the
// daemon sees a caller that went away: a deadline that passed would have it
// restart itself.
func TestAnAppThatDoesNotAnswerIsNoWedge(t *testing.T) {
	h := &silentHost{}
	l := NewHostLink(h)
	if _, err := l.tool(context.Background(), "app_state", nil, 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the conductor is told %v", err)
	}
	if h.err != context.Canceled || errors.Is(h.cause, context.DeadlineExceeded) || h.dated {
		t.Errorf("the daemon sees %v, %v, a deadline %v", h.err, h.cause, h.dated)
	}
}

type silentHost struct {
	webHost
	err, cause error
	dated      bool
}

func (h *silentHost) Dispatch(ctx context.Context, _ string, _ map[string]any) (Answer, error) {
	_, h.dated = ctx.Deadline()
	<-ctx.Done()
	h.err, h.cause = ctx.Err(), context.Cause(ctx)
	return Answer{Texts: []string{"cancelled"}, IsError: true}, nil
}

func TestARunHasOneConductor(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	link := &fakeLink{session: "s1", phones: warm}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.c.Conduct(ctx, link) }()
	link.waitFor(t, func(calls []fakeCall) bool { return len(calls) > 0 })

	// A second conductor is refused when it resumes, not when it first
	// conducts.
	_, err := Resume(r.store, r.cfg, "com.example.game", time.Now, r.logf)
	if err == nil || !strings.Contains(err.Error(), "already being conducted") {
		t.Fatalf("a second Resume of the open run = %v", err)
	}
	// Status reads without the lock, so it works while the run is conducted.
	st, err := Inspect(r.store, r.cfg, "com.example.game", time.Now, r.logf)
	if err != nil {
		t.Fatalf("Inspect while conducted: %v", err)
	}
	if !strings.Contains(st.Status(), "run ") {
		t.Fatalf("status: %q", st.Status())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// With the first one gone the run can be resumed and conducted again,
	// and the lock is let go when that Conduct ends.
	for i := 0; i < 2; i++ {
		second, err := Resume(r.store, r.cfg, "com.example.game", time.Now, r.logf)
		if err != nil {
			t.Fatalf("Resume %d after the first stopped: %v", i, err)
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		cancel2()
		if err := second.Conduct(ctx2, link); err != nil {
			t.Fatalf("Conduct %d after the first stopped: %v", i, err)
		}
	}
}

// A conductor refused the run's lock has written nothing: no id stamped on
// the checklist, no row for a step it added.
func TestRefusedResumeWritesNothing(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	hold, err := r.store.lockRun(r.c.Run().ID, "com.example.game") // another process conducting
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	edited := r.file() + "- [ ] **Phone:** Added while it runs → shown\n"
	if err := os.WriteFile(r.path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	rowsBefore, err := r.store.Steps(r.c.Run().ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Resume(r.store, r.cfg, "com.example.game", time.Now, r.logf); err == nil || !strings.Contains(err.Error(), "already being conducted") {
		t.Fatalf("Resume while another process conducts = %v", err)
	}
	if got := r.file(); got != edited {
		t.Fatalf("the refused Resume wrote the checklist:\n%s", got)
	}
	rowsAfter, err := r.store.Steps(r.c.Run().ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rowsAfter) != len(rowsBefore) {
		t.Fatalf("the refused Resume wrote step rows: %d before, %d after", len(rowsBefore), len(rowsAfter))
	}
}

// A lock that fails for a reason other than "someone else holds it" says so,
// and does not call the run conducted by another process.
func TestRunLockReportsItsOwnFailure(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	was := flock
	flock = func(int, int) error { return syscall.EBADF }
	defer func() { flock = was }()
	_, err := r.store.lockRun(r.c.Run().ID, "com.example.game")
	if err == nil || strings.Contains(err.Error(), "already being conducted") || !errors.Is(err, syscall.EBADF) {
		t.Fatalf("a failing flock = %v", err)
	}
}

type fakeCall struct {
	method string
	params map[string]any
}

// fakeLink is one app session on one device, and what spyder knows of its
// devices.
type fakeLink struct {
	nobodys
	phones
	session string
	device  string // spyder's id for the device; "" is the phone's
	dialIn  bool

	mu    sync.Mutex
	calls []fakeCall
}

func (l *fakeLink) Sessions(ctx context.Context, app string) ([]AppSession, error) {
	device := l.device
	if device == "" {
		device = ownPhone.ID
	}
	return []AppSession{{ID: l.session, Device: device, Phone: l.phones[strings.ToLower(device)], DialIn: l.dialIn}}, nil
}
func (l *fakeLink) Ready(ctx context.Context) error { return nil }
func (l *fakeLink) State(ctx context.Context, session string) (AppState, error) {
	return AppState{Boot: "boot-1", Run: 0}, nil
}
func (l *fakeLink) Call(ctx context.Context, session, method string, params map[string]any) (AppState, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, fakeCall{method, params})
	return AppState{Boot: "boot-1"}, nil
}

func (l *fakeLink) Ask(ctx context.Context, verb string, args map[string]any, wait time.Duration) (any, error) {
	return nil, errors.New("this app is not worked by a machine")
}

func (l *fakeLink) snapshot() []fakeCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]fakeCall(nil), l.calls...)
}

func (l *fakeLink) waitFor(t *testing.T, ok func([]fakeCall) bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok(l.snapshot()) {
			return
		}
	}
	t.Fatalf("never happened; calls: %v", l.snapshot())
}

// lateLink knows no name until its devices are listed.
type lateLink struct {
	*fakeLink
	listed func() bool
}

func (l *lateLink) Identify(ctx context.Context, name string) (Phone, error) {
	if !l.listed() {
		return Phone{}, ErrUnpinned
	}
	return l.fakeLink.Identify(ctx, name)
}

func TestADeviceSpyderHadNotListedYetIsAttendedOnceItIs(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	var mu sync.Mutex
	loaded, looks := false, 0
	looked := make(chan struct{}) // closed at the third look
	link := &lateLink{fakeLink: &fakeLink{session: "s1", phones: warm}, listed: func() bool {
		mu.Lock()
		defer mu.Unlock()
		if looks++; looks == 3 {
			close(looked)
		}
		return loaded
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.c.Conduct(ctx, link) }()
	defer func() { cancel(); <-done }()

	// First seen as an unlisted device: looked at again, and sent nothing.
	bounded, stop := context.WithTimeout(context.Background(), patience)
	defer stop()
	select {
	case <-looked:
	case <-bounded.Done():
		t.Fatal("an unlisted device is not looked at again")
	}
	if calls := link.snapshot(); len(calls) != 0 {
		t.Fatalf("an unlisted device was called: %v", calls)
	}
	mu.Lock()
	loaded = true
	mu.Unlock()
	// Once the devices load it is the Phone, and shown the Phone's pill.
	runID := r.c.Run().ID
	link.waitFor(t, func(c []fakeCall) bool {
		for _, call := range c {
			if call.method == "review_state" && call.params["run"] == runID && strings.HasPrefix(call.params["pill"].(string), "Review · Phone") {
				return true
			}
		}
		return false
	})
}
