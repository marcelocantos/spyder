// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package notice

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRunIsPassedOnlyToAJevonsThatTakesIt(t *testing.T) {
	for help, want := range map[string]bool{"  -run value\n": true, "  -severity string\n": false} {
		var raised []string
		j := &Jevons{
			LookPath: func(string) (string, error) { return "/fake/jevons", nil },
			Run: func(_ string, args ...string) ([]byte, error) {
				switch {
				case slices.Contains(args, "-h"):
					return []byte(help), nil
				case slices.Contains(args, "--key"):
					raised = args
				}
				return []byte("usage: raise"), nil
			},
		}
		if err := j.Raise(Notice{Key: "k", Title: "t", Run: []string{"echo hi"}}); err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(raised, "--run"); got != want {
			t.Errorf("help %q: %v", help, raised)
		}
	}
	if got := ShellQuote("a'$(x)"); got != `'a'\''$(x)'` {
		t.Errorf("quoted %s", got)
	}
}

// A jevons that refuses the raise with a button still gets the notice without
// one; the Mac banner is only for a jevons that takes neither. A warning from a
// raise that succeeded is logged. Nothing here runs the command.
func TestARefusedCommandStillRaisesTheNotice(t *testing.T) {
	for name, c := range map[string]struct {
		said            string
		refuseAll       bool
		raises, banners int
	}{
		"refuses the command":   {"refused the command: no", false, 2, 0},
		"older, without --run":  {"flag provided but not defined: -run\nUsage of notify raise:", false, 2, 0},
		"refuses all":           {"refused the command: no", true, 2, 1},
		"timed out":             {"", true, 1, 1},
		"service not listening": {"dial unix notices.sock: connect: connection refused", true, 1, 1},
	} {
		var raises, banners int
		var warned []string
		j := &Jevons{
			LookPath: func(string) (string, error) { return "/fake/jevons", nil },
			Run: func(_ string, args ...string) ([]byte, error) {
				switch {
				case slices.Contains(args, "-h"):
					return []byte("  -run value\n"), nil
				case slices.Contains(args, "--key"):
					raises++
					if c.refuseAll || slices.Contains(args, "--run") {
						return []byte(c.said), errors.New("exit status 1")
					}
				}
				return []byte("usage: raise"), nil
			},
			Warn:     func(msg string, _ ...any) { warned = append(warned, msg) },
			Fallback: Banner{Notify: func(string, string, string) error { banners++; return nil }},
		}
		if err := j.Raise(Notice{Key: "k", Title: "t", Run: []string{"echo hi"}}); err != nil {
			t.Fatal(err)
		}
		if raises != c.raises || banners != c.banners || len(warned) == 0 {
			t.Errorf("%s: %d raises, %d banners, warned %q", name, raises, banners, warned)
		}
	}
	var warned []string
	j := &Jevons{
		LookPath: func(string) (string, error) { return "/fake/jevons", nil },
		Run: func(_ string, args ...string) ([]byte, error) {
			if slices.Contains(args, "--key") {
				return []byte("jevons notify: WARNING: spyder/k was raised, but: Command 1 has no button.\n"), nil
			}
			return []byte("usage: raise\n  -run value\n"), nil
		},
		Warn: func(_ string, args ...any) {
			for _, a := range args {
				if s, ok := a.(string); ok {
					warned = append(warned, s)
				}
			}
		},
	}
	if err := j.Raise(Notice{Key: "k", Title: "t", Run: []string{"echo hi"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(warned, " "), "has no button") {
		t.Errorf("warned %q", warned)
	}
}
