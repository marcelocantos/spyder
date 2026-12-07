// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package wedge

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"testing"
	"time"
)

// Characterisation of the usbmux wedge episode (🎯T272). Each row is one
// legal phase and the event that enters or leaves it. The two booleans
// are a source count: a new bool on wedgeState fails the combination
// lock until the row list and the baseline move together.

const wedgeBoolCombinationBaseline = 4

// wedgeBoolFields is the source order of wedgeState's mode booleans.
// since is a timestamp, not a mode.
var wedgeBoolFields = []string{"inEpisode", "attempted"}

func TestWedgeEpisodePhases(t *testing.T) {
	saveW, saveC, saveR, saveM, saveN := isWedgedFn, captureFn, recoverFn, missingFn, nowFn
	t.Cleanup(func() {
		isWedgedFn, captureFn, recoverFn, missingFn, nowFn = saveW, saveC, saveR, saveM, saveN
	})
	clearRecentLogs()
	t.Cleanup(clearRecentLogs)

	wedged := false
	missing := []string{"00008130-0009702E1110001C"}
	clock := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	var recoveries int
	isWedgedFn = func() (bool, int, int, error) { return wedged, 3, 2, nil }
	captureFn = func(_, _ string) {}
	recoverFn = func(context.Context) error { recoveries++; return nil }
	missingFn = func() ([]string, error) { return missing, nil }
	nowFn = func() time.Time { return clock }
	ctx := context.Background()

	t.Run("clear", func(t *testing.T) {
		wedged = false
		recoveries = 0
		st := wedgeState{inEpisode: true, attempted: true, since: clock}
		reconcile(ctx, "clear", &st)
		if st.inEpisode || st.attempted || !st.since.IsZero() || recoveries != 0 {
			t.Fatalf("after clear: inEpisode=%v attempted=%v since=%v recoveries=%d", st.inEpisode, st.attempted, st.since, recoveries)
		}
	})

	t.Run("rising edge", func(t *testing.T) {
		wedged = true
		recoveries = 0
		var st wedgeState
		reconcile(ctx, "rise", &st)
		if !st.inEpisode || st.attempted || !st.since.Equal(clock) || recoveries != 0 {
			t.Fatalf("after rising edge: inEpisode=%v attempted=%v since=%v recoveries=%d", st.inEpisode, st.attempted, st.since, recoveries)
		}
	})

	t.Run("confirm window not elapsed", func(t *testing.T) {
		wedged = true
		recoveries = 0
		st := wedgeState{inEpisode: true, since: clock}
		clock = clock.Add(confirmWindow - time.Second)
		t.Cleanup(func() { clock = clock.Add(-confirmWindow + time.Second) })
		reconcile(ctx, "early", &st)
		if !st.inEpisode || st.attempted || recoveries != 0 {
			t.Fatalf("inside the window: inEpisode=%v attempted=%v recoveries=%d", st.inEpisode, st.attempted, recoveries)
		}
	})

	t.Run("kill once", func(t *testing.T) {
		wedged = true
		recoveries = 0
		st := wedgeState{inEpisode: true, since: clock}
		clock = clock.Add(confirmWindow)
		reconcile(ctx, "due", &st)
		if !st.inEpisode || !st.attempted || recoveries != 1 {
			t.Fatalf("at the window: inEpisode=%v attempted=%v recoveries=%d", st.inEpisode, st.attempted, recoveries)
		}
		clock = clock.Add(time.Minute)
		reconcile(ctx, "again", &st)
		if !st.attempted || recoveries != 1 {
			t.Fatalf("second pass: attempted=%v recoveries=%d; want one kill", st.attempted, recoveries)
		}
	})
}

func TestWedgeBooleanCombinations(t *testing.T) {
	if len(wedgeBoolFields) != 2 || 1<<len(wedgeBoolFields) != wedgeBoolCombinationBaseline {
		t.Fatalf("wedge bool table %v; baseline combinations %d", wedgeBoolFields, wedgeBoolCombinationBaseline)
	}
	got := scanBoolFields(t, "monitor.go", "wedgeState")
	if !reflect.DeepEqual(got, wedgeBoolFields) {
		t.Fatalf("wedgeState bools are %v; the table names %v", got, wedgeBoolFields)
	}
}

func scanBoolFields(t *testing.T, file, structName string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != structName {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				t.Fatalf("%s is not a struct", structName)
			}
			var names []string
			for _, field := range st.Fields.List {
				id, ok := field.Type.(*ast.Ident)
				if !ok || id.Name != "bool" {
					continue
				}
				for _, n := range field.Names {
					names = append(names, n.Name)
				}
			}
			return names
		}
	}
	t.Fatalf("struct %s not found in %s", structName, file)
	return nil
}
