// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
)

// muteApp is an app that records the audio_set_muted calls it gets.
type muteApp struct {
	conn net.Conn
	mu   sync.Mutex
	// calls is every audio_set_muted's muted value, in order.
	calls []bool
	// failFirst makes the first audio_set_muted answer an error.
	failFirst bool
	// muted is the state audio_status reports and audio_set_muted changes.
	muted bool
}

func dialMuteApp(t *testing.T, port int, bundle string, methods []string, failFirst bool) *muteApp {
	t.Helper()
	return dialMuteAppState(t, port, bundle, methods, failFirst, false)
}

func dialMuteAppState(t *testing.T, port int, bundle string, methods []string, failFirst, alreadyMuted bool) *muteApp {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	a := &muteApp{conn: conn, failFirst: failFirst, muted: alreadyMuted}
	t.Cleanup(func() { _ = conn.Close() })
	helloParams, _ := appchannel.PackParams(appchannel.Hello{AppName: "game", AppVersion: "1",
		BundleID: bundle, Methods: appchannel.MethodDescriptors(methods...)})
	if err := appchannel.WriteFrame(conn, &appchannel.Envelope{ID: 1, Method: appchannel.MethodHello, Params: helloParams}); err != nil {
		t.Fatal(err)
	}
	if _, err := appchannel.ReadFrame(conn); err != nil {
		t.Fatal(err)
	}
	go a.serve()
	return a
}

func (a *muteApp) serve() {
	for {
		env, err := appchannel.ReadFrame(a.conn)
		if err != nil {
			return
		}
		if !env.IsRequest() {
			continue
		}
		var result any = map[string]bool{"ok": true}
		var rerr *appchannel.RPCError
		if env.Method == "audio_status" {
			a.mu.Lock()
			result = map[string]any{"muted": a.muted, "scope": "process"}
			a.mu.Unlock()
		}
		if env.Method == "audio_set_muted" {
			var p struct {
				Muted bool `msgpack:"muted"`
			}
			_ = appchannel.UnpackParams(env.Params, &p)
			a.mu.Lock()
			first := len(a.calls) == 0
			a.calls = append(a.calls, p.Muted)
			fail := a.failFirst && first
			a.mu.Unlock()
			if fail {
				result, rerr = nil, &appchannel.RPCError{Code: -32000, Message: "audio_set_muted: SDL device gain operation failed"}
			} else {
				a.mu.Lock()
				a.muted = p.Muted
				a.mu.Unlock()
				result = map[string]any{"muted": p.Muted, "scope": "process"}
			}
		}
		_ = appchannel.WriteFrame(a.conn, &appchannel.Envelope{ID: env.ID, Result: mustPack(result), Error: rerr})
	}
}

func mustPack(v any) []byte {
	if v == nil {
		return nil
	}
	b, _ := appchannel.PackParams(v)
	return b
}

func (a *muteApp) muteCalls() []bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]bool(nil), a.calls...)
}

func callPing(t *testing.T, h *Handler, args map[string]any) {
	t.Helper()
	args["method"] = "ping"
	res, err := h.dispatch(context.Background(), "app_call", args)
	if err != nil || res.IsError {
		t.Fatalf("app_call: %v %v", err, textOf(res))
	}
}

func dialInArgs(bundle string) map[string]any {
	return map[string]any{"device": appchannel.DialInLoopback, "bundle_id": bundle}
}

// A dev build that dials in and that nobody has taken over stays audible; the
// first tool call that takes it mutes it, once, and an explicit unmute from
// the lab run afterwards is left alone.
func TestDialInSessionMutedWhenALabRunTakesIt(t *testing.T) {
	h, port := startDialInHandler(t)
	app := dialMuteApp(t, port, "com.example.game", []string{"ping", "audio_status", "audio_set_muted"}, false)
	waitForAppSession(t, h)

	// By itself, and through calls that only look: audible.
	time.Sleep(100 * time.Millisecond)
	if got := app.muteCalls(); len(got) != 0 {
		t.Fatalf("a dial-in nobody took was muted: %v", got)
	}
	if res, err := h.dispatch(context.Background(), "app_channel_list", map[string]any{}); err != nil || res.IsError {
		t.Fatalf("app_channel_list: %v %v", err, textOf(res))
	}
	if got := app.muteCalls(); len(got) != 0 {
		t.Fatalf("listing sessions muted one: %v", got)
	}

	callPing(t, h, dialInArgs("com.example.game"))
	if got := app.muteCalls(); len(got) != 1 || !got[0] {
		t.Fatalf("taking the session should mute it once, got %v", got)
	}
	callPing(t, h, dialInArgs("com.example.game"))
	callPing(t, h, dialInArgs("com.example.game"))
	if got := app.muteCalls(); len(got) != 1 {
		t.Fatalf("a session is muted when taken, not on every call: %v", got)
	}
}

// ensure_session on a dial-in peer is a take as well.
func TestEnsureSessionOnDialInMutes(t *testing.T) {
	h, port := startDialInHandler(t)
	app := dialMuteApp(t, port, "com.example.game", []string{"ping", "audio_status", "audio_set_muted"}, false)
	waitForAppSession(t, h)
	res, err := h.dispatch(context.Background(), "ensure_session", dialInArgs("com.example.game"))
	if err != nil || res.IsError {
		t.Fatalf("ensure_session: %v %v", err, textOf(res))
	}
	if got := app.muteCalls(); len(got) != 1 || !got[0] {
		t.Fatalf("ensure_session should mute, got %v", got)
	}
}

// An app that has no audio_set_muted has nothing to mute; the call goes through.
func TestDialInWithoutMuteMethodStillTaken(t *testing.T) {
	h, port := startDialInHandler(t)
	app := dialMuteApp(t, port, "com.example.game", []string{"ping"}, false)
	waitForAppSession(t, h)
	callPing(t, h, dialInArgs("com.example.game"))
	if got := app.muteCalls(); len(got) != 0 {
		t.Fatalf("muted an app that does not advertise it: %v", got)
	}
}

// A mute that failed is tried again at the next take, not forgotten.
func TestFailedMuteIsRetriedAtTheNextTake(t *testing.T) {
	h, port := startDialInHandler(t)
	app := dialMuteApp(t, port, "com.example.game", []string{"ping", "audio_status", "audio_set_muted"}, true)
	waitForAppSession(t, h)
	callPing(t, h, dialInArgs("com.example.game"))
	callPing(t, h, dialInArgs("com.example.game"))
	callPing(t, h, dialInArgs("com.example.game"))
	if got := app.muteCalls(); len(got) != 2 || !got[1] {
		t.Fatalf("expected the failed mute and one retry that held, got %v", got)
	}
}

// A launched session is already muted by its launch: spyder does not touch it.
func TestLaunchedSessionNotMutedByTake(t *testing.T) {
	h := startAppChannelHandler(t)
	_, port := openListener(t, h)
	app := dialMuteApp(t, port, "com.example.smoke", []string{"ping", "audio_status", "audio_set_muted"}, false)
	waitForAppSession(t, h)
	callPing(t, h, map[string]any{})
	if got := app.muteCalls(); len(got) != 0 {
		t.Fatalf("a launched session was muted by spyder: %v", got)
	}
}

// An app that is already muted (a self-update carried the mute over its
// reopen) is left as it is: no second call.
func TestAlreadyMutedSessionNotMutedAgain(t *testing.T) {
	h, port := startDialInHandler(t)
	app := dialMuteAppState(t, port, "com.example.game", []string{"ping", "audio_status", "audio_set_muted"}, false, true)
	waitForAppSession(t, h)
	callPing(t, h, dialInArgs("com.example.game"))
	if got := app.muteCalls(); len(got) != 0 {
		t.Fatalf("an already-muted session was muted again: %v", got)
	}
}
