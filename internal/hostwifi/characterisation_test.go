// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package hostwifi

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"testing"

	"github.com/marcelocantos/spyder/internal/appchannel"
)

// Characterisation of the host Wi-Fi episode (🎯T272). Each row is one
// legal phase and the event that enters or leaves it. consecutiveBad is
// a counter. The three booleans are a source count: a new bool on
// episodeState fails the combination lock until the row list and the
// baseline move together.

const hostwifiBoolCombinationBaseline = 8

// hostwifiBoolFields is the source order of episodeState's mode booleans.
var hostwifiBoolFields = []string{"inEpisode", "attempted", "declined"}

func TestHostwifiEpisodePhases(t *testing.T) {
	wifi := Status{Device: "en0", Connected: true, SSID: "Home"}
	stale := appchannel.ConnectivityReport{PingFailures: 1}
	healthy := appchannel.ConnectivityReport{}
	ctx := context.Background()

	t.Run("clear", func(t *testing.T) {
		report := stale
		var confirms int
		deps := wifiDeps(wifi, &report, func(context.Context, string) (bool, error) {
			confirms++
			return false, nil
		}, func(context.Context, string) error { return nil })
		var st episodeState
		reconcile(ctx, deps, &st, "warmup")
		reconcile(ctx, deps, &st, "decline")
		if !st.declined || !st.inEpisode {
			t.Fatalf("setup did not enter declined: %+v", st)
		}
		report = healthy
		reconcile(ctx, deps, &st, "clear")
		if st.inEpisode || st.attempted || st.declined || st.consecutiveBad != 0 {
			t.Fatalf("after clear: %+v", st)
		}
	})

	t.Run("rising edge", func(t *testing.T) {
		report := stale
		var confirms int
		var atPrompt episodeState
		deps := wifiDeps(wifi, &report, func(context.Context, string) (bool, error) {
			confirms++
			return false, errors.New("dialog unavailable")
		}, func(context.Context, string) error {
			t.Fatal("bounce ran on the rising edge")
			return nil
		})
		// The confirm callback needs the live state. Rebind it once st exists.
		var st episodeState
		deps.Confirm = func(context.Context, string) (bool, error) {
			confirms++
			atPrompt = st
			return false, errors.New("dialog unavailable")
		}
		reconcile(ctx, deps, &st, "warmup")
		if confirms != 0 || st.inEpisode {
			t.Fatalf("first bad cycle confirmed=%d state=%+v; want no prompt", confirms, st)
		}
		reconcile(ctx, deps, &st, "rise")
		if confirms != 1 || !atPrompt.inEpisode || atPrompt.attempted || atPrompt.declined {
			t.Fatalf("at prompt confirms=%d state=%+v", confirms, atPrompt)
		}
		if !st.inEpisode || st.attempted || st.declined {
			t.Fatalf("after a failed prompt: %+v; want still prompting", st)
		}
	})

	t.Run("decline", func(t *testing.T) {
		report := stale
		var confirms, bounces int
		deps := wifiDeps(wifi, &report, func(context.Context, string) (bool, error) {
			confirms++
			return false, nil
		}, func(context.Context, string) error {
			bounces++
			return nil
		})
		var st episodeState
		reconcile(ctx, deps, &st, "warmup")
		reconcile(ctx, deps, &st, "decline")
		if !st.inEpisode || st.attempted || !st.declined || bounces != 0 || confirms != 1 {
			t.Fatalf("after decline: %+v confirms=%d bounces=%d", st, confirms, bounces)
		}
		reconcile(ctx, deps, &st, "again")
		if confirms != 1 || bounces != 0 || !st.declined {
			t.Fatalf("re-prompted after decline: confirms=%d bounces=%d state=%+v", confirms, bounces, st)
		}
	})

	t.Run("bounce once", func(t *testing.T) {
		report := stale
		var confirms, bounces int
		deps := wifiDeps(wifi, &report, func(context.Context, string) (bool, error) {
			confirms++
			return true, nil
		}, func(context.Context, string) error {
			bounces++
			return errors.New("bounce failed")
		})
		var st episodeState
		reconcile(ctx, deps, &st, "warmup")
		reconcile(ctx, deps, &st, "bounce")
		if !st.inEpisode || !st.attempted || st.declined || bounces != 1 || confirms != 1 {
			t.Fatalf("after bounce: %+v confirms=%d bounces=%d", st, confirms, bounces)
		}
		reconcile(ctx, deps, &st, "again")
		if confirms != 1 || bounces != 1 || !st.attempted {
			t.Fatalf("bounced twice: confirms=%d bounces=%d state=%+v", confirms, bounces, st)
		}
	})
}

func wifiDeps(wifi Status, report *appchannel.ConnectivityReport, confirm func(context.Context, string) (bool, error), bounce func(context.Context, string) error) Deps {
	return Deps{
		ReadStatus: func() (Status, error) { return wifi, nil },
		AppChannel: func() appchannel.ConnectivityReport { return *report },
		UsbWedged:  func() (bool, error) { return false, nil },
		Confirm:    confirm,
		Bounce:     bounce,
	}
}

func TestHostwifiBooleanCombinations(t *testing.T) {
	if len(hostwifiBoolFields) != 3 || 1<<len(hostwifiBoolFields) != hostwifiBoolCombinationBaseline {
		t.Fatalf("hostwifi bool table %v; baseline combinations %d", hostwifiBoolFields, hostwifiBoolCombinationBaseline)
	}
	got := scanEpisodeBools(t)
	if !reflect.DeepEqual(got, hostwifiBoolFields) {
		t.Fatalf("episodeState bools are %v; the table names %v", got, hostwifiBoolFields)
	}
}

func scanEpisodeBools(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "monitor.go", nil, 0)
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
			if !ok || ts.Name.Name != "episodeState" {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				t.Fatal("episodeState is not a struct")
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
	t.Fatal("episodeState not found")
	return nil
}
