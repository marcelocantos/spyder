// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package wedge

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
	"time"
)

// confirmWindowLiteral is today's confirmWindow. It is written out so a
// change to the var fails confirm_window_not_elapsed or kill_once.
const confirmWindowLiteral = 25 * time.Second

func TestRatchet_WedgeEpisode(t *testing.T) {
	ctx := context.Background()
	missing := []string{"00008103-001122334455667A"}

	t.Run("clear_stays_clear", func(t *testing.T) {
		now, recs := wedgeStubs(t, false, nil, nil)
		var st wedgeState
		reconcile(ctx, "clear", &st)
		assertWedge(t, st, *now, false, false, true, *recs, 0)
	})

	t.Run("clear_ends_episode", func(t *testing.T) {
		now, recs := wedgeStubs(t, false, missing, nil)
		st := wedgeState{inEpisode: true, attempted: true, since: *now}
		reconcile(ctx, "clear", &st)
		assertWedge(t, st, *now, false, false, true, *recs, 0)
	})

	t.Run("rising_edge", func(t *testing.T) {
		now, recs := wedgeStubs(t, true, missing, nil)
		var st wedgeState
		reconcile(ctx, "rising", &st)
		assertWedge(t, st, *now, true, false, false, *recs, 0)
	})

	// held is one nanosecond under 25s: no kill. Exactly 25s: kill once.
	t.Run("confirm_window_not_elapsed", func(t *testing.T) {
		now, recs := wedgeStubs(t, true, missing, nil)
		start := *now
		st := wedgeState{inEpisode: true, since: start}
		*now = start.Add(confirmWindowLiteral - time.Nanosecond)
		reconcile(ctx, "confirm", &st)
		assertWedge(t, st, start, true, false, false, *recs, 0)
	})

	t.Run("kill_once", func(t *testing.T) {
		now, recs := wedgeStubs(t, true, missing, nil)
		start := *now
		st := wedgeState{inEpisode: true, since: start}
		*now = start.Add(confirmWindowLiteral)
		reconcile(ctx, "confirm", &st)
		assertWedge(t, st, start, true, true, false, *recs, 1)
	})

	t.Run("already_attempted_no_second_kill", func(t *testing.T) {
		now, recs := wedgeStubs(t, true, missing, nil)
		start := *now
		st := wedgeState{inEpisode: true, attempted: true, since: start}
		*now = start.Add(confirmWindowLiteral + time.Minute)
		reconcile(ctx, "again", &st)
		assertWedge(t, st, start, true, true, false, *recs, 0)
	})

	// The other side of "a missing device": the window has elapsed and
	// usbmux has lost nobody, so today's code does not kill.
	t.Run("elapsed_without_missing_device", func(t *testing.T) {
		now, recs := wedgeStubs(t, true, nil, nil)
		start := *now
		st := wedgeState{inEpisode: true, since: start}
		*now = start.Add(confirmWindowLiteral)
		reconcile(ctx, "confirm", &st)
		assertWedge(t, st, start, true, false, false, *recs, 0)
	})

	t.Run("elapsed_missing_lookup_error", func(t *testing.T) {
		now, recs := wedgeStubs(t, true, nil, errors.New("coredevice down"))
		start := *now
		st := wedgeState{inEpisode: true, since: start}
		*now = start.Add(confirmWindowLiteral)
		reconcile(ctx, "confirm", &st)
		assertWedge(t, st, start, true, false, false, *recs, 0)
	})

	// attempted && !inEpisode is representable. A wedge absorbs it into
	// the already-attempted episode and does not kill again.
	t.Run("attempted_outside_episode", func(t *testing.T) {
		now, recs := wedgeStubs(t, true, missing, nil)
		st := wedgeState{attempted: true}
		reconcile(ctx, "rising", &st)
		assertWedge(t, st, *now, true, true, false, *recs, 0)
	})

	t.Run("tunnel_start_rising_edge", func(t *testing.T) {
		_, recs := wedgeStubs(t, false, nil, nil)
		NoteLogLine(`write unix ->/var/run/usbmuxd: broken pipe`)
		NoteLogLine(`failed to start tunnel`)
		NoteLogLine(`write unix ->/var/run/usbmuxd: broken pipe`)
		var st wedgeState
		reconcile(ctx, "log", &st)
		if !st.inEpisode || !st.attempted || *recs != 1 {
			t.Fatalf("in=%v attempted=%v recoveries=%d; want episode attempted once", st.inEpisode, st.attempted, *recs)
		}
	})

	t.Run("tunnel_start_no_second_kill", func(t *testing.T) {
		_, recs := wedgeStubs(t, false, nil, nil)
		NoteLogLine(`write unix ->/var/run/usbmuxd: broken pipe`)
		NoteLogLine(`failed to start tunnel`)
		NoteLogLine(`write unix ->/var/run/usbmuxd: broken pipe`)
		st := wedgeState{inEpisode: true, attempted: true}
		reconcile(ctx, "log", &st)
		if !st.inEpisode || !st.attempted || *recs != 0 {
			t.Fatalf("in=%v attempted=%v recoveries=%d; want no second kill", st.inEpisode, st.attempted, *recs)
		}
	})
}

func assertWedge(t *testing.T, st wedgeState, since time.Time, in, attempted, sinceZero bool, recs, wantRecs int) {
	t.Helper()
	if st.inEpisode != in || st.attempted != attempted || st.since.IsZero() != sinceZero || recs != wantRecs {
		t.Fatalf("in=%v attempted=%v sinceZero=%v recoveries=%d; want in=%v attempted=%v sinceZero=%v recoveries=%d",
			st.inEpisode, st.attempted, st.since.IsZero(), recs, in, attempted, sinceZero, wantRecs)
	}
	if !sinceZero && !st.since.Equal(since) {
		t.Fatalf("since=%s; want %s", st.since, since)
	}
}

func wedgeStubs(t *testing.T, wedged bool, missing []string, missingErr error) (*time.Time, *int) {
	t.Helper()
	clearRecentLogs()
	t.Cleanup(clearRecentLogs)
	saveW, saveC, saveR, saveM, saveN := isWedgedFn, captureFn, recoverFn, missingFn, nowFn
	t.Cleanup(func() {
		isWedgedFn, captureFn, recoverFn, missingFn, nowFn = saveW, saveC, saveR, saveM, saveN
	})
	clock := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	var recs int
	isWedgedFn = func() (bool, int, int, error) { return wedged, 3, 1, nil }
	captureFn = func(string, string) {}
	recoverFn = func(context.Context) error { recs++; return nil }
	missingFn = func() ([]string, error) { return append([]string(nil), missing...), missingErr }
	nowFn = func() time.Time { return clock }
	return &clock, &recs
}

// TestRatchet_WedgeSourceCounts locks the two booleans (four combinations).
func TestRatchet_WedgeSourceCounts(t *testing.T) {
	got := structBools(t, "monitor.go", "wedgeState")
	want := []string{"attempted", "inEpisode"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("wedge booleans %v; want %v (4 combinations)", got, want)
	}
}

func structBools(t *testing.T, filename, structName string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != structName {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return true
		}
		for _, f := range st.Fields.List {
			id, ok := f.Type.(*ast.Ident)
			if !ok || id.Name != "bool" {
				continue
			}
			for _, name := range f.Names {
				names = append(names, name.Name)
			}
		}
		return false
	})
	sortStrings(names)
	return names
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
