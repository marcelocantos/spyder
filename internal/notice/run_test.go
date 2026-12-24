// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package notice

import (
	"slices"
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
