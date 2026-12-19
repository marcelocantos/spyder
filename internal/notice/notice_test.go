// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package notice

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type memSink struct {
	raises []Notice
	clears []string
}

func (m *memSink) Raise(n Notice) error {
	m.raises = append(m.raises, n)
	return nil
}

func (m *memSink) Clear(key string) error {
	m.clears = append(m.clears, key)
	return nil
}

func TestJevonsRun_HungNotifyDoesNotBlockPastItsBudget(t *testing.T) {
	old := noticeRunBudget
	noticeRunBudget = 100 * time.Millisecond
	t.Cleanup(func() { noticeRunBudget = old })
	start := time.Now()
	out, err := (&Jevons{}).run("/bin/sleep", "2")
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("jevons notify ran %s (out=%q err=%v)", elapsed, out, err)
	}
	if err == nil {
		t.Fatal("hung notify returned success")
	}
}

func TestJevonsAbsentUsesFallback(t *testing.T) {
	fb := &memSink{}
	var runs int
	j := &Jevons{
		LookPath: func(name string) (string, error) {
			if name != "jevons" {
				return "", errors.New("not found")
			}
			return "/usr/local/bin/jevons", nil
		},
		Run: func(string, ...string) ([]byte, error) {
			runs++
			return []byte("jevons: notify: unknown subcommand \"notify\""), errors.New("exit status 1")
		},
		Fallback: fb,
	}
	n := Notice{Key: "device:ipad/approval", Title: "Approval needed on iPad", Body: "Tap Allow on iPad within 60 s", Severity: SeverityWarning}
	if err := j.Raise(n); err != nil {
		t.Fatal(err)
	}
	if err := j.Clear("device:ipad/approval"); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || len(fb.raises) != 1 || fb.raises[0].Body != n.Body || len(fb.clears) != 1 {
		t.Fatalf("runs=%d raises=%+v clears=%v", runs, fb.raises, fb.clears)
	}
}

func TestJevonsRaiseAndClearArgv(t *testing.T) {
	var got []string
	j := &Jevons{
		LookPath: func(name string) (string, error) {
			if name != "jevons-standalone" {
				return "", errors.New("not found")
			}
			return "/bin/jevons-standalone", nil
		},
		Run: func(name string, args ...string) ([]byte, error) {
			got = append(got, name+" "+strings.Join(args, " "))
			if len(args) == 1 && args[0] == "notify" {
				return []byte("usage: jevons notify raise|clear"), errors.New("exit status 1")
			}
			return nil, nil
		},
	}
	err := j.Raise(Notice{
		Key: "device:ipad/approval", Title: "Approval needed on iPad",
		Body: "Tap Allow on iPad within 60 s", Action: "spyder agent retry iPad", Severity: SeverityWarning,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Raise(Notice{
		Key: "device:ipad/ready", Title: "iPad automation is ready",
		Action: "https://example.test/ipad", Severity: SeverityInfo,
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Clear("device:ipad/approval"); err != nil {
		t.Fatal(err)
	}
	wantRaise := "/bin/jevons-standalone notify raise --source spyder --key device:ipad/approval --title Approval needed on iPad --body Tap Allow on iPad within 60 s --severity warning"
	wantReady := "/bin/jevons-standalone notify raise --source spyder --key device:ipad/ready --title iPad automation is ready --action https://example.test/ipad --severity info"
	wantClear := "/bin/jevons-standalone notify clear --source spyder --key device:ipad/approval"
	if len(got) != 4 || got[1] != wantRaise || got[2] != wantReady || got[3] != wantClear {
		t.Fatalf("%q", got)
	}
}

func TestJevonsUnknownOnRaiseFallsBack(t *testing.T) {
	fb := &memSink{}
	j := &Jevons{
		LookPath: func(name string) (string, error) {
			if name != "jevons-standalone" {
				return "", errors.New("not found")
			}
			return "/bin/jevons-standalone", nil
		},
		Run: func(_ string, args ...string) ([]byte, error) {
			if len(args) == 1 {
				return []byte("raise"), nil
			}
			return []byte("jevons: notify: unknown subcommand \"raise\""), errors.New("exit status 1")
		},
		Fallback: fb,
	}
	if err := j.Raise(Notice{Key: "k", Title: "Approval needed on iPad", Body: "Tap Allow"}); err != nil {
		t.Fatal(err)
	}
	if len(fb.raises) != 1 {
		t.Fatalf("fallback raises %+v", fb.raises)
	}
	if err := j.Clear("k"); err != nil {
		t.Fatal(err)
	}
	if len(fb.clears) != 1 {
		t.Fatalf("later clear did not stay on the fallback: %+v", fb.clears)
	}
}

func TestJevonsRefusalLogsAndContinues(t *testing.T) {
	fb := &memSink{}
	var warns []string
	var runs int
	j := &Jevons{
		LookPath: func(name string) (string, error) {
			if name != "jevons-standalone" {
				return "", errors.New("not found")
			}
			return "/bin/jevons-standalone", nil
		},
		Run: func(_ string, args ...string) ([]byte, error) {
			runs++
			if len(args) == 1 {
				return []byte("usage: jevons notify raise --title TITLE"), errors.New("exit status 1")
			}
			return []byte("notices socket refused"), errors.New("exit status 1")
		},
		Warn:     func(msg string, _ ...any) { warns = append(warns, msg) },
		Fallback: fb,
	}
	n := Notice{Key: "device:ipad/approval", Title: "Approval needed on iPad", Body: "Tap Allow on iPad within 60 s", Severity: SeverityWarning}
	if err := j.Raise(n); err != nil {
		t.Fatal(err)
	}
	if err := j.Raise(n); err != nil {
		t.Fatal(err)
	}
	if len(fb.raises) != 2 || fb.raises[0].Body != n.Body {
		t.Fatalf("fallback %+v", fb.raises)
	}
	if len(warns) != 2 || warns[0] != "jevons notify refused" || warns[1] != "jevons notify refused" {
		t.Fatalf("warns %q", warns)
	}
	if runs != 3 {
		t.Fatalf("runs %d", runs)
	}
}

func TestJevonsMissingExecutableLogsAndContinues(t *testing.T) {
	fb := &memSink{}
	var warns int
	j := &Jevons{
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Run: func(string, ...string) ([]byte, error) {
			t.Fatal("ran jevons")
			return nil, nil
		},
		Warn:     func(string, ...any) { warns++ },
		Fallback: fb,
	}
	if err := j.Raise(Notice{Key: "k", Title: "Approval needed"}); err != nil {
		t.Fatal(err)
	}
	if err := j.Clear("k"); err != nil {
		t.Fatal(err)
	}
	if len(fb.raises) != 1 || len(fb.clears) != 1 || warns != 1 {
		t.Fatalf("raises %d clears %d warns %d", len(fb.raises), len(fb.clears), warns)
	}
}

func TestJevonsMissingWithoutFallbackReturnsNil(t *testing.T) {
	j := &Jevons{
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Warn:     func(string, ...any) {},
	}
	if err := j.Raise(Notice{Key: "k", Title: "Approval needed"}); err != nil {
		t.Fatal(err)
	}
	if err := j.Clear("k"); err != nil {
		t.Fatal(err)
	}
}

func TestBannerIncludesInstruction(t *testing.T) {
	var message string
	b := Banner{Notify: func(_, _, m string) error {
		message = m
		return nil
	}}
	body := "Run `spyder agent retry iPad` while holding the device, then tap Allow within 60 s"
	if err := b.Raise(Notice{
		Key: "device:ipad/approval", Title: "Approval needed on iPad", Body: body, Action: "spyder agent retry iPad",
	}); err != nil {
		t.Fatal(err)
	}
	if message != "Approval needed on iPad\n"+body {
		t.Fatalf("banner %q", message)
	}
	if err := b.Raise(Notice{
		Key: "k", Title: "Approval needed on iPad", Body: "Tap Allow", Action: "https://example.test/ipad",
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message, "https://example.test/ipad") {
		t.Fatalf("banner %q", message)
	}
}

func TestWithServiceHome(t *testing.T) {
	prev := serviceHome
	t.Cleanup(func() { serviceHome = prev })
	serviceHome = func() string { return "/svc/home" }
	got := withServiceHome([]string{"PATH=/bin"})
	if len(got) != 2 || got[1] != "JEVONS_HOME=/svc/home" {
		t.Fatal(got)
	}
	kept := withServiceHome([]string{"JEVONS_HOME=/already"})
	if len(kept) != 1 || kept[0] != "JEVONS_HOME=/already" {
		t.Fatal(kept)
	}
	serviceHome = func() string { return "" }
	plain := withServiceHome([]string{"PATH=/bin"})
	if len(plain) != 1 || plain[0] != "PATH=/bin" {
		t.Fatal(plain)
	}
}
