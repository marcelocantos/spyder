// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package hostwifi

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/marcelocantos/spyder/internal/appchannel"
)

// TestRatchet_HostWifiEpisode drives reconcile across the eight boolean
// combinations and the events that enter and leave an episode.
// Evaluate treats ConsecutiveBad < 1 as not yet solid. reconcile passes
// consecutiveBad-1 after incrementing, so one bad cycle (the counter
// landing on 1) does not prompt and the next bad cycle does.
func TestRatchet_HostWifiEpisode(t *testing.T) {
	ctx := context.Background()

	t.Run("one_bad_cycle_does_not_prompt", func(t *testing.T) {
		deps, confirms, bounces := wifiDeps(t, true, false, nil, nil)
		var st episodeState
		reconcile(ctx, deps, &st, "partial")
		assertWifi(t, st, false, false, false, 1, *confirms, 0, *bounces, 0)
	})

	// Each stored combination, already one bad cycle in, sees a solid
	// hypothesis. Confirm declines, so a prompt sets declined and does not bounce.
	combos := []struct {
		name                     string
		in, attempted, declined  bool
		wantIn, wantAtt, wantDec bool
		wantConfirms             int
	}{
		{"idle_rising_edge_declines", false, false, false, true, false, true, 1},
		{"declined_without_episode_stays_declined", false, false, true, true, false, true, 0},
		{"attempted_without_episode_does_not_prompt", false, true, false, true, true, false, 0},
		{"attempted_and_declined_without_episode", false, true, true, true, true, true, 0},
		{"prompting_then_decline", true, false, false, true, false, true, 1},
		{"declined_does_not_reprompt", true, false, true, true, false, true, 0},
		{"attempted_does_not_rebounce", true, true, false, true, true, false, 0},
		{"attempted_and_declined_does_not_reprompt", true, true, true, true, true, true, 0},
	}
	for _, c := range combos {
		t.Run(c.name, func(t *testing.T) {
			deps, confirms, bounces := wifiDeps(t, true, false, nil, nil)
			st := episodeState{inEpisode: c.in, attempted: c.attempted, declined: c.declined, consecutiveBad: 1}
			reconcile(ctx, deps, &st, "solid")
			assertWifi(t, st, c.wantIn, c.wantAtt, c.wantDec, 2, *confirms, c.wantConfirms, *bounces, 0)
		})
	}

	t.Run("clear_ends_episode", func(t *testing.T) {
		deps, confirms, bounces := wifiDeps(t, false, false, nil, nil)
		st := episodeState{inEpisode: true, attempted: true, declined: true, consecutiveBad: 5}
		reconcile(ctx, deps, &st, "clear")
		assertWifi(t, st, false, false, false, 0, *confirms, 0, *bounces, 0)
	})

	t.Run("status_error_clears", func(t *testing.T) {
		deps, _, _ := wifiDeps(t, true, false, nil, nil)
		deps.ReadStatus = func() (Status, error) { return Status{}, errors.New("no port") }
		st := episodeState{inEpisode: true, attempted: true, declined: true, consecutiveBad: 4}
		reconcile(ctx, deps, &st, "read")
		if st.inEpisode || st.attempted || st.declined || st.consecutiveBad != 0 {
			t.Fatalf("state %+v; want cleared", st)
		}
	})

	t.Run("confirm_error_stays_prompting", func(t *testing.T) {
		deps, confirms, bounces := wifiDeps(t, true, false, errors.New("dialog"), nil)
		st := episodeState{consecutiveBad: 1}
		reconcile(ctx, deps, &st, "solid")
		assertWifi(t, st, true, false, false, 2, *confirms, 1, *bounces, 0)
	})

	// Approved bounce whose recheck is healthy leaves the episode.
	// bounceSettleDelay sleeps two seconds on this path; the error path
	// above the success row does not, and attempted_does_not_rebounce
	// covers the attempted flag without the sleep.
	t.Run("bounce_success_clears", func(t *testing.T) {
		deps, confirms, bounces := wifiDeps(t, true, true, nil, nil)
		var st episodeState
		reconcile(ctx, deps, &st, "warmup")
		reconcile(ctx, deps, &st, "bounce")
		assertWifi(t, st, false, false, false, 0, *confirms, 1, *bounces, 1)
	})
}

func assertWifi(t *testing.T, st episodeState, in, attempted, declined bool, bad, confirms, wantConfirms, bounces, wantBounces int) {
	t.Helper()
	if st.inEpisode != in || st.attempted != attempted || st.declined != declined || st.consecutiveBad != bad ||
		confirms != wantConfirms || bounces != wantBounces {
		t.Fatalf("in=%v attempted=%v declined=%v bad=%d confirms=%d bounces=%d; want in=%v attempted=%v declined=%v bad=%d confirms=%d bounces=%d",
			st.inEpisode, st.attempted, st.declined, st.consecutiveBad, confirms, bounces,
			in, attempted, declined, bad, wantConfirms, wantBounces)
	}
}

// wifiDeps reports Wi-Fi associated and, when stress is set, one ping failure.
// approve makes Confirm return true. When the bounce succeeds and healthyAfter
// is set, the next AppChannel read is healthy (the post-bounce recheck).
func wifiDeps(t *testing.T, stress, healthyAfter bool, confirmErr, bounceErr error) (Deps, *int, *int) {
	t.Helper()
	var confirms, bounces int
	healthy := false
	return Deps{
		ReadStatus: func() (Status, error) {
			return Status{Device: "en0", Connected: true, SSID: "Lab"}, nil
		},
		AppChannel: func() appchannel.ConnectivityReport {
			if healthy {
				return appchannel.ConnectivityReport{}
			}
			if !stress {
				return appchannel.ConnectivityReport{}
			}
			return appchannel.ConnectivityReport{PingFailures: 1}
		},
		UsbWedged: func() (bool, error) { return false, nil },
		Confirm: func(context.Context, string) (bool, error) {
			confirms++
			if confirmErr != nil {
				return false, confirmErr
			}
			return healthyAfter || bounceErr != nil, nil
		},
		Bounce: func(context.Context, string) error {
			bounces++
			if bounceErr != nil {
				return bounceErr
			}
			if healthyAfter {
				healthy = true
			}
			return nil
		},
	}, &confirms, &bounces
}

// TestRatchet_HostWifiSourceCounts locks the three booleans (eight combinations).
func TestRatchet_HostWifiSourceCounts(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "monitor.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "episodeState" {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return false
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
	want := []string{"attempted", "declined", "inEpisode"}
	if len(names) != 3 || names[0] != want[0] || names[1] != want[1] || names[2] != want[2] {
		t.Fatalf("hostwifi booleans %v; want %v (8 combinations)", names, want)
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
