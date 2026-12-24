// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/chromedp/chromedp"
)

// tweakStub is one app with two tweaks, "speed" and "grip", both 5. Holding
// list or set keeps back the next such reply, with what it read or before it
// applies.
type tweakStub struct {
	mu                sync.Mutex
	values            map[string]any
	list, set         *held
	holdList, holdSet atomic.Bool
	ctx               context.Context
	t                 *testing.T
}

func newTweakStub(t *testing.T) *tweakStub {
	s := &tweakStub{t: t, values: map[string]any{"speed": 5, "grip": 5}, list: newHeld(), set: newHeld()}
	ctx, url := dashboardTab(t, s.serve)
	s.ctx = ctx
	t.Cleanup(func() { close(s.list.release); close(s.set.release) })
	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	watchSettled(t, ctx)
	pickApp(t, ctx, "Alpha")
	s.wait("the first load", s.value("speed")+` === '5'`)
	return s
}

func (s *tweakStub) serve(w http.ResponseWriter, r *http.Request) {
	var args struct {
		Name  string `json:"name"`
		Value any    `json:"value"`
	}
	_ = json.NewDecoder(r.Body).Decode(&args)
	switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
	case "app_channel_list":
		appList(w, appSession("aaaaaaaaaaaaaaaa", "Alpha", "tweak_list"),
			appSession("bbbbbbbbbbbbbbbb", "Bravo"))
	case "app_tweak_list":
		s.mu.Lock()
		list := []any{}
		for _, n := range []string{"speed", "grip"} {
			list = append(list, map[string]any{"name": n, "value": s.values[n], "default": 0})
		}
		s.mu.Unlock()
		if s.holdList.CompareAndSwap(true, false) {
			s.list.wait()
		}
		toolReply(w, list)
	case "app_tweak_set":
		if s.holdSet.CompareAndSwap(true, false) {
			// Applied at once, answered late.
			s.mu.Lock()
			s.values[args.Name] = args.Value
			s.mu.Unlock()
			s.set.wait()
		} else {
			s.mu.Lock()
			s.values[args.Name] = args.Value
			s.mu.Unlock()
		}
		toolReply(w, map[string]any{})
	case "app_tweak_reset":
		s.mu.Lock()
		s.values = map[string]any{"speed": 0, "grip": 0}
		s.mu.Unlock()
		toolReply(w, map[string]any{})
	default:
		toolReply(w, map[string]any{})
	}
}

func (s *tweakStub) input(name string) string {
	return `document.querySelector('#tw-body input[data-name="` + name + `"]')`
}

func (s *tweakStub) value(name string) string {
	return `(` + s.input(name) + ` || {}).value`
}

func (s *tweakStub) wait(what, js string) {
	s.t.Helper()
	until(s.t, s.ctx, what, js, `document.querySelector('#tw-body').innerHTML + ' ' + [...document.querySelectorAll('#tw-body input')].map(i => i.value)`)
}

func (s *tweakStub) eval(js string) { s.t.Helper(); eval[bool](s.t, s.ctx, `(`+js+`, true)`) }

func (s *tweakStub) typeInto(name, text string) {
	s.eval(`(i => { i.value = '` + text + `'; i.dispatchEvent(new Event('input')); })(` + s.input(name) + `)`)
}

func (s *tweakStub) press(name string) { s.eval(s.input(name) + `.onkeydown({key: 'Enter'})`) }

func (s *tweakStub) shows(name, value string, dirty bool) {
	s.t.Helper()
	got := eval[string](s.t, s.ctx, `(i => i.value + ' ' + i.classList.contains('dirty'))(`+s.input(name)+`)`)
	want := value + map[bool]string{false: " false", true: " true"}[dirty]
	if got != want {
		s.t.Errorf("%s shows %q (value, unsent), want %q", name, got, want)
	}
}

// Typing the same value again, after the click, is a new edit: a late Reset
// all must keep it.
func TestDashboard_LateResetKeepsRetypedValue(t *testing.T) {
	s := newTweakStub(t)
	s.typeInto("grip", "7")
	eval[bool](t, s.ctx, `(() => { const real = callTool; window.letReset = null;
		callTool = (tool, args) => tool !== 'app_tweak_reset' ? real(tool, args)
			: new Promise(r => { window.letReset = r; }).then(() => real(tool, args));
		document.querySelector('#tw-reset-all').click(); return true; })()`)
	pickApp(t, s.ctx, "Bravo")
	pickApp(t, s.ctx, "Alpha")
	s.wait("Alpha again", s.value("grip")+` === '5'`)
	s.typeInto("grip", "7")
	s.eval(`letReset()`)
	s.wait("the reset values", s.value("speed")+` === '0'`)
	s.shows("grip", "7", true)
}

// A reload that read before a Set must not undo what the Set shows.
func TestDashboard_StaleReloadAfterSet(t *testing.T) {
	s := newTweakStub(t)
	s.holdList.Store(true)
	s.eval(`document.querySelector('#tw-reset-all').click()`)
	await(t, s.ctx, "the reload after the reset", s.list.arrived)
	s.typeInto("speed", "42")
	s.press("speed")
	s.wait("the set being reported", `document.querySelector('#toast').textContent === 'set speed'`)
	eval[bool](t, s.ctx, `(settled.length = 0, true)`)
	s.list.release <- struct{}{}
	s.wait("the reload being dealt with", `settled.includes('tweaks')`)
	s.wait("a read from after the set", s.value("grip")+` === '0' && `+s.value("speed")+` === '42'`)
	s.shows("speed", "42", false)
}

// A Set that answers after a later Reset all says nothing about the field.
func TestDashboard_LateSetAfterReset(t *testing.T) {
	s := newTweakStub(t)
	s.holdSet.Store(true)
	s.typeInto("speed", "42")
	s.press("speed")
	await(t, s.ctx, "the set", s.set.arrived)
	s.eval(`document.querySelector('#tw-reset-all').click()`)
	s.wait("the reset values", s.value("speed")+` === '0'`)
	s.set.release <- struct{}{}
	s.wait("the set being reported", `document.querySelector('#toast').textContent === 'set speed'`)
	s.shows("speed", "0", false)
}

// An app that restarts comes back as a new session. What is on screen for the
// old one must say so; a failed app list says nothing about any session.
func TestDashboard_RestartedAppIsMarkedDisconnected(t *testing.T) {
	var restarted, offline atomic.Bool
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		var args struct {
			Session string `json:"session_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&args)
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
		case "app_channel_list":
			if offline.Load() {
				http.Error(w, "restarting", http.StatusBadGateway)
				return
			}
			id := "1111111111111111"
			if restarted.Load() {
				id = "2222222222222222"
			}
			appList(w, appSession(id, "Alpha"))
		case "app_log_get":
			if restarted.Load() && args.Session[0] == '1' {
				http.Error(w, "no such session", http.StatusNotFound)
				return
			}
			toolReply(w, map[string]any{"lines": []any{map[string]any{"format": "from-" + args.Session[:1]}}})
		default:
			toolReply(w, map[string]any{})
		}
	})
	const marked = `(e => !!e && !e.classList.contains('hidden'))(document.querySelector('#gone'))`
	const stat = `document.querySelector('#log-stat').textContent`

	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	pickApp(t, ctx, "Alpha")
	clickTab(t, ctx, "logs")
	until(t, ctx, "the first lines", `document.querySelector('#log-body').innerText.includes('from-1')`, stat)

	offline.Store(true)
	eval[bool](t, ctx, `(refreshApps(), true)`)
	until(t, ctx, "the list failing", `document.querySelector('#conn').textContent === 'offline'`, stat)
	if eval[bool](t, ctx, marked) {
		t.Error("a failed app list marked the session disconnected")
	}
	offline.Store(false)

	restarted.Store(true)
	eval[bool](t, ctx, `(refreshApps(), true)`)
	until(t, ctx, "the disconnected mark", marked, `document.querySelector('.main').innerText`)
	clickTab(t, ctx, "tweaks")
	clickTab(t, ctx, "logs")
	if !eval[bool](t, ctx, stat+`.includes('disconnected')`) || !eval[bool](t, ctx, marked) {
		t.Errorf("reopened log of a gone session is unlabelled: %q", eval[string](t, ctx, stat))
	}
	if !eval[bool](t, ctx, `document.querySelector('#log-body').innerText.includes('from-1')`) {
		t.Error("the old session's lines were not kept")
	}
	pickApp(t, ctx, "Alpha")
	until(t, ctx, "the new session's lines", `document.querySelector('#log-body').innerText.includes('from-2')`, stat)
	if eval[bool](t, ctx, marked+` || `+stat+`.includes('disconnected session')`) {
		t.Errorf("the new session is marked disconnected: %q", eval[string](t, ctx, stat))
	}
}

// Logs of sessions that have gone are kept only so far, and the tab says when
// some history has been let go.
func TestDashboard_DisconnectedLogsAreBounded(t *testing.T) {
	ctx, url := dashboardTab(t, func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
		case "app_channel_list":
			appList(w, appSession("aaaaaaaaaaaaaaaa", "Alpha"))
		case "app_log_get":
			lines := []any{}
			for range 5001 {
				lines = append(lines, map[string]any{"format": "x"})
			}
			toolReply(w, map[string]any{"lines": lines})
		default:
			toolReply(w, map[string]any{})
		}
	})
	const stat = `document.querySelector('#log-stat').textContent`
	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		t.Fatalf("open: %v", err)
	}
	eval[bool](t, ctx, `(() => { for (let i = 0; i < 103; i++) logFor('old' + i).lines = [{format: 'o'}]; return true; })()`)
	eval[bool](t, ctx, `(refreshApps(), true)`)
	until(t, ctx, "old logs being let go", `logs.size <= 8`, `String(logs.size)`)
	if !eval[bool](t, ctx, `logs.has('old102') && !logs.has('old0')`) {
		t.Error("the newest logs are the ones to keep")
	}
	pickApp(t, ctx, "Alpha")
	clickTab(t, ctx, "logs")
	until(t, ctx, "both truncations being shown",
		stat+`.includes('older lines trimmed') && `+stat+`.includes('95 disconnected')`, stat)
}
