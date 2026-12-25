// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const sample = `# Small Game: review checklist

Read this first. It is not under a step.

| Platform | Install |
|---|---|
| Android | the test build |

## Pass 1: Phone (Test Handset, build 20)

Install the build on the Phone. Everything cross-platform is here.

- [ ] **Phone:** Open the game → the title shows (N12: a code note) <!-- r:aaa -->
- [ ] **Phone:** Tap the gear → Settings opens <!-- r:bbb tap=gear -->
- [ ] **Phone:** Kill the app and relaunch → three pieces stay <!-- r:ccc restart -->
- [ ] **Phone:** Check Settings, Apps → version ` + "`4.0.0`" + ` <!-- r:ddd away -->
- [ ] **Phone:** Airplane mode on → everything works <!-- r:eee by-hand -->
- [ ] **Phone:** Open the browser offline → the browser cannot load <!-- r:fff by-hand -->
- [ ] **Phone:** A step that reads badly → fine <!-- r:ggg say="Say this instead" -->
- [ ] **Phone:** Compare both screens → same <!-- r:hhh on=phone,tablet -->

## Pass 2: Tablet (iPad) <!-- on=tablet -->

- [ ] **Tablet:** Buy with the sandbox account → the locks go <!-- r:ppp -->

## Pass 3: Other device <!-- on=iphone -->

Only for iPhone-only traits.

- [ ] **iPhone:** Look at the notch → nothing overlaps <!-- r:iii -->
`

var testDevices = []Device{
	{Name: "phone", Spyder: "Phone", Label: "Phone", Say: "the Phone"},
	{Name: "tablet", Spyder: "Tablet", Label: "Tablet", Say: "Tablet"},
	{Name: "iphone", Spyder: "iPhone", Label: "iPhone", Say: "an iPhone"},
}

type rig struct {
	t     *testing.T
	path  string
	store *Store
	cfg   Config
	c     *Conductor
	now   time.Time
	log   []string
}

func newRig(t *testing.T, text string) *rig {
	t.Helper()
	dir := t.TempDir()
	r := &rig{t: t, path: filepath.Join(dir, "review-checklist.md"), now: time.Unix(1_800_000_000, 0)}
	if err := os.WriteFile(r.path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(dir, "review.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	r.store = store
	r.cfg = Config{Devices: testDevices, Checklists: map[string]string{"com.example.game": r.path}}
	return r
}

func (r *rig) logf(format string, args ...any) { r.log = append(r.log, format) }

func (r *rig) start(opt StartOptions) int {
	r.t.Helper()
	opt.App = "com.example.game"
	c, added, err := Start(r.store, r.cfg, opt, func() time.Time { return r.now }, r.logf)
	if err != nil {
		r.t.Fatal(err)
	}
	r.c = c
	return added
}

func (r *rig) file() string {
	r.t.Helper()
	raw, err := os.ReadFile(r.path)
	if err != nil {
		r.t.Fatal(err)
	}
	return string(raw)
}

func (r *rig) boxOf(id string) string {
	r.t.Helper()
	for _, line := range strings.Split(r.file(), "\n") {
		if strings.Contains(line, "r:"+id) {
			return line[strings.Index(line, "["):][:3]
		}
	}
	r.t.Fatalf("no line with r:%s", id)
	return ""
}

func wantSay(t *testing.T, show Show, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(show.Say, p) {
			t.Fatalf("spoken %q lacks %q", show.Say, p)
		}
	}
}

func TestParseReadsStepsScopesAndWords(t *testing.T) {
	c, err := ParseChecklist("x.md", []byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Steps) != 10 {
		t.Fatalf("steps = %d, want 10", len(c.Steps))
	}
	byID := map[string]Step{}
	for _, s := range c.Steps {
		byID[s.ID] = s
	}
	if !byID["ccc"].Restart || !byID["ddd"].Away || !byID["eee"].ByHand {
		t.Fatal("restart, away or by-hand was not read")
	}
	if byID["ggg"].Say != "Say this instead" {
		t.Fatalf("say = %q", byID["ggg"].Say)
	}
	if got := byID["hhh"].Devices; len(got) != 2 || got[0] != "phone" || got[1] != "tablet" {
		t.Fatalf("on=phone,tablet read as %v", got)
	}
	if got := byID["ppp"].Devices; len(got) != 1 || got[0] != "tablet" {
		t.Fatalf("a heading's on=tablet did not reach its step: %v", got)
	}
	if got := byID["iii"].Devices; len(got) != 1 || got[0] != "iphone" {
		t.Fatalf("the next heading's scope: %v", got)
	}
	if len(byID["aaa"].Devices) != 0 {
		t.Fatal("a step that names no device must name none: it is the first device's")
	}
	if c.Title != "Small Game: review checklist" {
		t.Fatalf("title = %q", c.Title)
	}
	sec := c.Sections[byID["aaa"].SectionLine]
	if sec.Title != "Pass 1: Phone (Test Handset, build 20)" || !strings.HasPrefix(sec.Prose, "Install the build") {
		t.Fatalf("section = %+v", sec)
	}
}

func TestAStoreStepIsAwayFromTheApp(t *testing.T) {
	c, err := ParseChecklist("x.md", []byte("# T\n\n- [ ] Play <!-- r:aaa -->\n- [ ] Buy <!-- r:bbb store -->\n\n## The store's build <!-- store -->\n\n- [ ] Restore <!-- r:ccc -->\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Steps[0].Away || !c.Steps[1].Away || !c.Steps[2].Away {
		t.Errorf("away: %v %v %v", c.Steps[0].Away, c.Steps[1].Away, c.Steps[2].Away)
	}
}

func TestParseRefusesDuplicateIdsAndUnknownWords(t *testing.T) {
	dup := "- [ ] a → b <!-- r:abc -->\n- [ ] c → d <!-- r:abc -->\n"
	_, err := ParseChecklist("x.md", []byte(dup))
	if err == nil || !strings.Contains(err.Error(), "x.md:2") || !strings.Contains(err.Error(), "also on line 1") {
		t.Fatalf("duplicate id: %v", err)
	}
	if _, err := ParseChecklist("x.md", []byte("- [ ] a → b <!-- r:abc wibble -->\n")); err == nil {
		t.Fatal("an unknown word must stop the run, not be skipped")
	}
	if _, err := ParseChecklist("x.md", []byte("- [ ] a → b <!-- r:a1 -->\n")); err == nil {
		t.Fatal("r:a1 is not an id")
	}
}

func TestStampAddsIdsAndChangesNothingElse(t *testing.T) {
	text := "# T\n\n- [ ] one → 1\n- [x] two → 2 <!-- tap=gear -->\n- [ ] three → 3 <!-- r:keep -->\n"
	r := newRig(t, text)
	if added := r.start(StartOptions{}); added != 2 {
		t.Fatalf("added = %d, want 2", added)
	}
	got := strings.Split(r.file(), "\n")
	want := strings.Split(text, "\n")
	if len(got) != len(want) {
		t.Fatalf("line count changed: %d → %d", len(want), len(got))
	}
	if !regexpMatch(`^- \[ \] one → 1 <!-- r:[a-z2-9]{3} -->$`, got[2]) {
		t.Fatalf("line 3 = %q", got[2])
	}
	if !regexpMatch(`^- \[x\] two → 2 <!-- r:[a-z2-9]{3} tap=gear -->$`, got[3]) {
		t.Fatalf("line 4 = %q", got[3])
	}
	if got[4] != want[4] || got[0] != want[0] {
		t.Fatal("a line that needed no id was changed")
	}
	// A second read finds nothing to add: ids are never minted twice.
	c, err := ReadChecklist(r.path)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := c.Stamp(); n != 0 {
		t.Fatalf("second stamp added %d", n)
	}
}

func regexpMatch(pattern, s string) bool {
	return regexpMust(pattern).MatchString(s)
}

func TestSpeakLeavesOutBracketsAndTheDeviceLabel(t *testing.T) {
	c, _ := ParseChecklist("x.md", []byte(sample))
	sp := c.Step("aaa").Speak(6, []string{"phone", "Phone"})
	if sp.Say != "Step 6. Open the game. You should see: the title shows." {
		t.Fatalf("say = %q", sp.Say)
	}
	if sp.Caption != "Step 6. Open the game. You should see: the title shows (N12: a code note)." {
		t.Fatalf("caption = %q", sp.Caption)
	}
	if sp.Short != "You should see: the title shows." {
		t.Fatalf("short = %q", sp.Short)
	}
	if got := c.Step("ddd").Speak(1, nil).Say; !strings.Contains(got, "version 4.0.0.") {
		t.Fatalf("backticks are spoken as written: %q", got)
	}
	if got := c.Step("ggg").Speak(2, []string{"Phone"}).Say; got != "Step 2. Say this instead." {
		t.Fatalf("say= replaces the text: %q", got)
	}
}

func TestStartRefusesAnUnknownDevice(t *testing.T) {
	r := newRig(t, "- [ ] a → b <!-- r:abc on=watch -->\n")
	_, _, err := Start(r.store, r.cfg, StartOptions{App: "com.example.game"}, time.Now, r.logf)
	if err == nil || !strings.Contains(err.Error(), `unknown device "watch"`) || !strings.Contains(err.Error(), ":1:") {
		t.Fatalf("err = %v", err)
	}
	if run, _ := r.store.OpenRun("com.example.game"); run != nil {
		t.Fatal("a refused checklist must not leave a run open")
	}
}

func TestThePhoneWalksOnlyItsOwnSteps(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})

	idle := r.c.Attach("phone", true)
	if idle.Active || idle.Pill != "Review · Phone · 6 steps" {
		t.Fatalf("idle = %+v", idle)
	}
	// Tapping the pill starts it: the game, the device, the count, then the
	// section's opening words.
	show := r.c.Tap("phone", "begin")
	wantSay(t, show, "Review of Small Game, on the Phone. 6 steps.", "Pass 1: Phone.", "Install the build on the Phone.")
	if strings.Contains(show.Say, "Test Handset") {
		t.Fatalf("round brackets are not spoken: %q", show.Say)
	}
	show = r.c.Tap("phone", "next")
	if show.Step != "aaa" || show.Pill != "1/6" {
		t.Fatalf("first step = %+v", show)
	}
	wantSay(t, show, "Step 1. Open the game. You should see: the title shows.")

	var said []string
	for i := 0; i < 20 && show.Pill != "Review · Phone · done"; i++ {
		show = r.c.Tap("phone", "next")
		said = append(said, show.Say)
	}
	all := strings.Join(said, "\n")
	for _, never := range []string{"sandbox", "notch", "Airplane mode", "Open the browser offline"} {
		if strings.Contains(all, never) {
			t.Fatalf("the Phone was told %q: %s", never, all)
		}
	}
	// The by-hand group is announced once and not walked.
	if strings.Count(all, "Pass 1: Phone: 2 steps to do by hand.") != 1 {
		t.Fatalf("by-hand announcement: %s", all)
	}
	// The pass ends by saying what waits for the other devices.
	wantSay(t, show, "That was the last step for the Phone. 6 passed, 0 skipped.", "2 steps are left to do by hand.",
		"2 steps are for Tablet and 1 for an iPhone.")
}

func TestNextTicksTheLineAndBackThenSkipUnticksIt(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	r.c.Tap("phone", "next") // the intro → step aaa
	if r.boxOf("aaa") != "[ ]" {
		t.Fatal("a step is not ticked on being reached")
	}
	show := r.c.Tap("phone", "next") // leaves aaa
	if r.boxOf("aaa") != "[x]" {
		t.Fatal("next did not tick the step's line")
	}
	if show.Step != "bbb" {
		t.Fatalf("after aaa comes %q", show.Step)
	}
	// Repeat changes nothing.
	if again := r.c.Tap("phone", "repeat"); again.Step != "bbb" || again.Say != show.Say {
		t.Fatalf("repeat = %+v", again)
	}
	// Back returns to the step before; its verdict stands until it is left again.
	if back := r.c.Tap("phone", "back"); back.Step != "aaa" {
		t.Fatalf("back = %+v", back)
	}
	if r.boxOf("aaa") != "[x]" {
		t.Fatal("back alone must not untick")
	}
	if show = r.c.Tap("phone", "skip"); show.Step != "bbb" {
		t.Fatalf("skip moved to %q", show.Step)
	}
	if r.boxOf("aaa") != "[ ]" {
		t.Fatal("a step left with skip stays unticked: the run takes its own tick off")
	}
	// Only the box changed anywhere in the file.
	if a, b := stripBoxes(r.file()), stripBoxes(sample); a != b {
		t.Fatalf("the writer changed more than a box:\n%s", a)
	}
}

func stripBoxes(s string) string {
	return strings.NewReplacer("[x]", "[ ]").Replace(s)
}

func TestSkippedStepsAreOfferedAgainAtTheEnd(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	r.c.Tap("phone", "next")
	show := r.c.Tap("phone", "skip") // aaa skipped
	for show.Pill != "Review · Phone · done" {
		show = r.c.Tap("phone", "next")
	}
	wantSay(t, show, "5 passed, 1 skipped.", "Tap next to go through the skipped steps.")
	show = r.c.Tap("phone", "next")
	if show.Step != "aaa" {
		t.Fatalf("the skipped step was not offered again: %+v", show)
	}
	show = r.c.Tap("phone", "next")
	wantSay(t, show, "6 passed, 0 skipped.")
	if r.boxOf("aaa") != "[x]" {
		t.Fatal("the step passed at the second asking is ticked")
	}
}

func TestAStepForTwoDevicesIsTickedWhenBothPassIt(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	show := r.c.Tap("phone", "next")
	for show.Pill != "Review · Phone · done" {
		show = r.c.Tap("phone", "next")
	}
	if r.boxOf("hhh") != "[ ]" {
		t.Fatal("on=phone,tablet is not ticked by the Phone alone")
	}
	// Tablet may start before or after: its pill names what is left.
	idle := r.c.Attach("tablet", true)
	if idle.Pill != "Review · Tablet · 2 steps" {
		t.Fatalf("tablet idle = %q", idle.Pill)
	}
	show = r.c.Tap("tablet", "begin")
	if show.Step != "hhh" {
		t.Fatalf("tablet starts at %+v", show)
	}
	r.c.Tap("tablet", "next")
	if r.boxOf("hhh") != "[x]" {
		t.Fatal("passed on both devices: ticked")
	}
}

func TestALaterPassNamesWhatThePhoneHasLeft(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	if got := r.c.Attach("tablet", true).Pill; got != "Review · Tablet · 2 steps · Phone has 6 left" {
		t.Fatalf("pill = %q", got)
	}
}

func TestADeviceNoStepNamesShowsNoPill(t *testing.T) {
	r := newRig(t, "## One\n\n- [ ] a → b <!-- r:abc -->\n")
	r.start(StartOptions{})
	if !r.c.Attach("tablet", true).None || !r.c.Attach("", true).None {
		t.Fatal("a device with no steps, or one the configuration does not list, shows no pill")
	}
	if r.c.Attach("phone", true).None {
		t.Fatal("the Phone has a step")
	}
}

func TestARestartKeepsThePlace(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	r.c.Tap("phone", "next")
	r.c.Tap("phone", "next") // at bbb
	// The app is force-stopped and relaunched: a new process. The run is at
	// the same step, and the pill waits for a tap.
	idle := r.c.Attach("phone", true)
	if idle.Active || idle.Pill != "Review · Phone · step 2 of 6" {
		t.Fatalf("after a restart: %+v", idle)
	}
	show := r.c.Tap("phone", "begin")
	if show.Step != "bbb" {
		t.Fatalf("resumed at %+v", show)
	}
	wantSay(t, show, "Carrying on. Step 2.")
	// A new conductor on the same facts finds the same place.
	c2, err := Resume(r.store, r.cfg, "com.example.game", time.Now, r.logf)
	if err != nil {
		t.Fatal(err)
	}
	if got := c2.Attach("phone", false); got.Step != "bbb" || !got.Active {
		t.Fatalf("a restarted conductor: %+v", got)
	}
	// A step that asks for the restart carries on without a tap, with what
	// the reviewer should now see.
	show = c2.Tap("phone", "next")
	if show.Step != "ccc" {
		t.Fatalf("at %+v", show)
	}
	show = c2.Attach("phone", true)
	if !show.Active || show.Say != "You should see: three pieces stay." {
		t.Fatalf("a restart step after the restart: %+v", show)
	}
}

func TestComingBackToTheAppRepeatsTheExpectation(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	for show := r.c.Tap("phone", "next"); show.Step != "ddd"; show = r.c.Tap("phone", "next") {
	}
	show, ok := r.c.Return("phone")
	if !ok || show.Say != "You should see: version 4.0.0." {
		t.Fatalf("return = %+v %v", show, ok)
	}
	r.c.Tap("phone", "end")
	if _, ok := r.c.Return("phone"); ok {
		t.Fatal("a pass that is not walking says nothing on return")
	}
}

func TestEndLeavesTheWalkUntilThePillIsTappedAgain(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	r.c.Tap("phone", "next")
	idle := r.c.Tap("phone", "end")
	if idle.Active || idle.Pill != "Review · Phone · step 1 of 6" {
		t.Fatalf("end = %+v", idle)
	}
	if got := r.c.Tap("phone", "next"); got.Active {
		t.Fatal("a button from a pill that is not walking must not move the review")
	}
	if r.boxOf("aaa") != "[ ]" {
		t.Fatal("nothing was passed")
	}
}

func TestABoxTickedByHandIsReadAsPassedAndNotWalked(t *testing.T) {
	r := newRig(t, strings.Replace(sample, "- [ ] **Phone:** Tap the gear", "- [x] **Phone:** Tap the gear", 1))
	r.start(StartOptions{})
	if got := r.c.Attach("phone", true).Pill; got != "Review · Phone · 5 steps" {
		t.Fatalf("pill = %q", got)
	}
	// Ticked in an editor during the run: read at the next look.
	r.c.Tap("phone", "begin")
	text := strings.Replace(r.file(), "- [ ] **Phone:** Kill the app", "- [x] **Phone:** Kill the app", 1)
	if err := os.WriteFile(r.path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	r.c.Sync()
	show := r.c.Tap("phone", "next") // intro → aaa
	show = r.c.Tap("phone", "next")  // aaa → ddd: bbb and ccc are ticked by hand
	if show.Step != "ddd" {
		t.Fatalf("after aaa comes %q, want ddd", show.Step)
	}
	if r.boxOf("bbb") != "[x]" || r.boxOf("ccc") != "[x]" {
		t.Fatal("a hand tick is never taken off")
	}
}

func TestFreshClearsTheBoxes(t *testing.T) {
	r := newRig(t, strings.Replace(sample, "- [ ] **Phone:** Tap the gear", "- [x] **Phone:** Tap the gear", 1))
	r.start(StartOptions{Fresh: true})
	if r.boxOf("bbb") != "[ ]" {
		t.Fatal("--fresh clears the boxes")
	}
	if got := r.c.Attach("phone", true).Pill; got != "Review · Phone · 6 steps" {
		t.Fatalf("pill = %q", got)
	}
}

func TestATickThatCannotBeWrittenIsOwedAndWrittenLater(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	r.c.Tap("phone", "next")
	moved := r.path + ".away"
	if err := os.Rename(r.path, moved); err != nil {
		t.Fatal(err)
	}
	show := r.c.Tap("phone", "next") // leaves aaa; the file is gone
	if show.Step != "bbb" {
		t.Fatalf("the walk goes on without the file: %+v", show)
	}
	if p := r.c.Problem(); !strings.Contains(p, "1 ticks not written") || !strings.Contains(p, "not found") {
		t.Fatalf("problem = %q", p)
	}
	if err := os.Rename(moved, r.path); err != nil {
		t.Fatal(err)
	}
	r.c.Sync()
	if r.boxOf("aaa") != "[x]" {
		t.Fatal("the owed tick was not written when the file came back")
	}
	if p := r.c.Problem(); p != "" {
		t.Fatalf("problem still %q", p)
	}
}

func TestAStepDeletedUnderThePassIsSaidSo(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	r.c.Tap("phone", "begin")
	r.c.Tap("phone", "next") // at aaa
	var kept []string
	for _, line := range strings.Split(r.file(), "\n") {
		if !strings.Contains(line, "r:aaa") {
			kept = append(kept, line)
		}
	}
	if err := os.WriteFile(r.path, []byte(strings.Join(kept, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	r.c.Sync()
	show := r.c.Tap("phone", "repeat")
	wantSay(t, show, "That step was removed.", "Tap the gear")
}

func TestOneOpenRunPerApp(t *testing.T) {
	r := newRig(t, sample)
	r.start(StartOptions{})
	if _, _, err := Start(r.store, r.cfg, StartOptions{App: "com.example.game"}, time.Now, r.logf); err == nil {
		t.Fatal("a second run while one is open")
	}
	if err := r.store.CloseRun(r.c.Run().ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Start(r.store, r.cfg, StartOptions{App: "com.example.game"}, time.Now, r.logf); err != nil {
		t.Fatalf("a new run after the old one closed: %v", err)
	}
}

func regexpMust(p string) interface{ MatchString(string) bool } { return regexp.MustCompile(p) }
