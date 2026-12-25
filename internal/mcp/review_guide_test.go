// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/review"
)

// reviewInventory is a phone and a tablet that say their tailnet names, one
// device without, and two entries that claim one name.
const reviewInventory = `[
 {"alias":"Phone","platform":"android","android_serial":"SERIAL1","tags":["personal"],"attrs":{"tailnet":"Phone-Node"}},
 {"alias":"Tablet","platform":"ios","ios_uuid":"00008103-000000000000001E","ios_coredevice":"11111111-2222-3333-4444-555555555555","attrs":{"tailnet":"tablet-node.tail1.ts.net","availability":"personal-daily"}},
 {"alias":"LabPhone","platform":"android","android_serial":"LAB1"},
 {"alias":"Wireless","platform":"android","android_serial":"192.0.2.7:5555"},
 {"alias":"TwinA","platform":"android","android_serial":"TWIN1","attrs":{"tailnet":"twin"}},
 {"alias":"TwinB","platform":"android","android_serial":"TWIN2","attrs":{"tailnet":"twin"}}
]`

func reviewHandler(t *testing.T) *Handler {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SPYDER_DATA_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "inventory.json"), []byte(reviewInventory), 0o600); err != nil {
		t.Fatal(err)
	}
	return NewHandler()
}

// Every name of a phone, the address its app dials in from included, is the
// one hardware id its sound is locked by; a name that could be two is none.
func TestAPhoneIsOnePhoneToTheReviewUnderEveryName(t *testing.T) {
	r := reviewHost{reviewHandler(t)}
	phone := review.Phone{Platform: "android", ID: "SERIAL1"}
	tablet := review.Phone{Platform: "ios", ID: "00008103-000000000000001E"}
	for ref, want := range map[string]review.Phone{
		"Phone": phone, "phone": phone, "SERIAL1": phone,
		"tailnet:phone-node.tail1.ts.net": phone, "tailnet:phone-node": phone,
		"Tablet": tablet, "11111111-2222-3333-4444-555555555555": tablet, "00008103-000000000000001E": tablet,
		"tailnet:tablet-node.tail1.ts.net": tablet,
	} {
		if p, ok, err := r.Known(ref); err != nil || !ok || p != want {
			t.Errorf("%s: %+v %v %v", ref, p, ok, err)
		}
	}
	// A name given with its domain is that node, and not its namesake on
	// another tailnet.
	for _, ref := range []string{"tailnet:phone-node-1.tail1.ts.net", "tailnet:tablet-node.tail2.ts.net", "tailnet:LabPhone", "lan:192.0.2.1", "Nobody"} {
		if p, ok, err := r.Known(ref); ok || err != nil {
			t.Errorf("%s: %+v %v", ref, p, err)
		}
	}
	if _, ok, err := r.Known("tailnet:twin.tail1.ts.net"); ok || err == nil || !strings.Contains(err.Error(), "TwinA and TwinB") {
		t.Errorf("a name two entries claim: %v %v", ok, err)
	}
	// An entry with only a wireless address is no phone, and neither is an
	// address the inventory does not hold: the phone there may have a serial.
	if _, ok, err := r.Known("Wireless"); ok || err == nil {
		t.Errorf("Wireless: %v %v", ok, err)
	}
	r.h.testHandlers = map[string]toolFunc{"devices": func(map[string]any) (*mcpgo.CallToolResult, error) {
		return toolText(`[{"uuid":"192.0.2.9:5555","platform":"android","model":"Big Phone"},{"uuid":"NEW1","platform":"android","model":"New Phone"}]`)
	}}
	link := review.NewHostLink(r)
	for _, ref := range []string{"Wireless", "192.0.2.7:5555", "Big Phone", "192.0.2.9:5555"} {
		if p, err := link.Identify(context.Background(), ref); err == nil {
			t.Errorf("%s is taken for %+v: a second lock on some phone", ref, p)
		}
	}
	if p, err := link.Identify(context.Background(), "New Phone"); err != nil || p.ID != "NEW1" {
		t.Errorf("a phone on its cable: %+v %v", p, err)
	}
	if !r.Personal(phone) || !r.Personal(tablet) || r.Personal(review.Phone{Platform: "android", ID: "LAB1"}) {
		t.Error("whose phones are personal")
	}
}

// probed is an Android adapter that says what a test wants of the person.
type probed struct {
	device.Adapter
	act device.Activity
}

func (p probed) Activity(context.Context, string) (device.Activity, error) { return p.act, nil }

func TestWhatAPhoneShowsOfItsOwnerReachesTheReview(t *testing.T) {
	h := reviewHandler(t)
	h.android = probed{act: device.Activity{ScreenOn: true, Unlocked: true, Foreground: "com.x", ForegroundKnown: true, ForegroundSupported: true, InputIdle: time.Minute, InputIdleKnown: true}}
	u, err := reviewHost{h}.Use(context.Background(), review.Phone{Platform: "android", ID: "SERIAL1"})
	if ago := time.Since(u.Touched); err != nil || !u.Awake || u.App != "com.x" || !u.AppKnown || !u.CanSay || ago < time.Minute || ago > 2*time.Minute {
		t.Errorf("%+v %v", u, err)
	}
	h.android = probed{act: device.Activity{ScreenOn: true}}
	if u, _ := (reviewHost{h}).Use(context.Background(), review.Phone{Platform: "android", ID: "SERIAL1"}); u.Awake || !u.Touched.IsZero() {
		t.Errorf("locked: %+v", u)
	}
}

// The verbs, as a client calls them: a run is opened, watched, read, pressed
// and closed; and none of it without the owner's credential.
func TestReviewVerbs(t *testing.T) {
	t.Setenv(OwnerGateEnv, "")
	h := reviewHandler(t)
	dir := filepath.Join(os.Getenv("SPYDER_DATA_DIR"), "review")
	if err := h.OpenReview(dir, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.RunReview(ctx) }()
	defer func() { cancel(); <-done; h.CloseReview() }()
	list := filepath.Join(t.TempDir(), "checklist.md")
	if err := os.WriteFile(list, []byte("# App: review\n## Pass 1: Phone <!-- on=phone -->\n- [ ] **Phone:** Look → it is there\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	say := func(ctx context.Context, verb string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := h.Dispatch(ctx, verb, args)
		if err != nil {
			t.Fatal(err)
		}
		if verb != "review_begin" && localauth.Trusted(ctx) {
			return answerOf(t, verb, res), res.IsError
		}
		return toolResultText(res), res.IsError
	}
	owner := localauth.WithTrusted(ctx)
	must := func(verb string, args map[string]any) string {
		t.Helper()
		text, failed := say(owner, verb, args)
		if failed {
			t.Fatalf("%s: %s", verb, text)
		}
		return text
	}
	for _, d := range reviewDefinitions() {
		if text, failed := say(ctx, d.Name, map[string]any{"app": "com.x"}); !failed || !strings.Contains(text, "owner_credential_required") {
			t.Errorf("%s without the credential: %s", d.Name, text)
		}
	}
	if got := must("review_status", nil); !strings.Contains(got, "no review is open") {
		t.Errorf("status: %s", got)
	}
	var feed review.Feed
	if err := json.Unmarshal([]byte(must("review_watch", nil)), &feed); err != nil || feed.Epoch == "" || len(feed.Runs) != 0 {
		t.Fatalf("%v %+v", err, feed)
	}
	if got := must("review_start", map[string]any{"app": "com.x", "checklist": list, "devices": map[string]any{"phone": "NOT-THERE"}}); !strings.Contains(got, "run 1 of com.x opened") {
		t.Errorf("start: %s", got)
	}
	if err := json.Unmarshal([]byte(must("review_watch", map[string]any{"epoch": feed.Epoch, "after": float64(feed.N)})), &feed); err != nil || len(feed.Runs) != 1 {
		t.Fatalf("%v %+v", err, feed)
	}
	if text, failed := say(owner, "review_press", map[string]any{"app": "com.x", "on": "phone", "button": "next", "id": "1"}); !failed || !strings.Contains(text, "passed by its reviewer") {
		t.Errorf("next: %s", text)
	}
	if text, failed := say(owner, "review_prove", map[string]any{"app": "com.x"}); !failed || !strings.Contains(text, "one lab phone") {
		t.Errorf("prove with no phone: %s", text)
	}
	must("review_close", map[string]any{"app": "com.x"})
	var v review.View
	if err := json.Unmarshal([]byte(must("review_read", map[string]any{"run": 1})), &v); err != nil || v.ClosedAt == 0 || len(v.Steps) != 1 {
		t.Errorf("%v %+v", err, v)
	}
}

// reviewedApp is an app with review mode, on the wire: it speaks the app
// channel to the daemon as one on a device does.
type reviewedApp struct {
	mu    sync.Mutex
	conn  net.Conn
	muted bool
	door  string
	run   int64
	pill  string
	taps  []map[string]any
	loud  bool // it was worked while it could be heard
	shown []string
}

func (a *reviewedApp) answer(method string, params map[string]any) any {
	a.mu.Lock()
	defer a.mu.Unlock()
	slice := func() any {
		return map[string]any{"boot": "one", "run": a.run, "pill": a.pill, "tap_count": len(a.taps), "taps": a.taps}
	}
	switch method {
	case appchannel.MethodStateQuery:
		if params["slice"] == "room" {
			return map[string]any{"door": a.door, "build": "b1"}
		}
		return slice()
	case appchannel.MethodAudioSetMuted:
		a.muted, _ = params["muted"].(bool)
	case "open":
		a.loud = a.loud || !a.muted
		a.door = "open"
	case "reset":
		a.door = "shut"
	case "review_state", "review_step":
		raw, _ := json.Marshal(params["run"])
		json.Unmarshal(raw, &a.run)
		a.pill, _ = params["pill"].(string)
		caption, _ := params["caption"].(string)
		a.shown = append(a.shown, a.pill+"|"+caption)
		return slice()
	}
	return map[string]any{}
}

func (a *reviewedApp) see(read func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	read()
}

// open starts the app on a device: it connects, and serves until the test ends.
func openReviewed(t *testing.T, h *Handler, deviceID string) *reviewedApp {
	t.Helper()
	l, err := h.appChannel.GetOrCreateListener(appchannel.AppKey{DeviceID: deviceID, BundleID: "com.example.room"})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", l.Port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	hello, _ := appchannel.PackParams(appchannel.Hello{AppName: "room", AppVersion: "1",
		Methods: appchannel.MethodDescriptors(appchannel.MethodPing, appchannel.MethodStateQuery, appchannel.MethodAudioSetMuted, "open", "reset", "review_state", "review_step"),
		Slices:  []appchannel.SliceDescriptor{{Name: "review"}, {Name: "room"}}})
	if err := appchannel.WriteFrame(conn, &appchannel.Envelope{ID: 1, Method: appchannel.MethodHello, Params: hello}); err != nil {
		t.Fatal(err)
	}
	if ack, err := appchannel.ReadFrame(conn); err != nil || ack.Error != nil {
		t.Fatal(err, ack)
	}
	a := &reviewedApp{conn: conn, door: "shut"}
	go func() {
		for {
			env, err := appchannel.ReadFrame(conn)
			if err != nil {
				return
			}
			if !env.IsRequest() {
				continue
			}
			var params map[string]any
			_ = msgpack.Unmarshal(env.Params, &params)
			result, _ := appchannel.PackParams(a.answer(env.Method, params))
			if appchannel.WriteFrame(conn, &appchannel.Envelope{ID: env.ID, Result: result}) != nil {
				return
			}
		}
	}()
	return a
}

// changing is an adapter whose owner may pick the phone up during a test.
type changing struct {
	device.Adapter
	mu   sync.Mutex
	act  device.Activity
	from time.Time
}

func (c *changing) Activity(context.Context, string) (device.Activity, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	act := c.act
	act.InputIdle = time.Since(c.from)
	return act, nil
}

// The whole of it, from the verb to an app at the end of a wire: on a lab
// phone the machine does its steps on a muted app, the reviewer passes theirs
// on the pill, and the checklist has both ticks. On a personal phone the pass
// gives the phone up when it is touched, and says so.
func TestAReviewFromTheVerbToTheApp(t *testing.T) {
	setup := func(t *testing.T, name, deviceID string, script string, android device.Adapter) (*Handler, *reviewedApp, string, func(string, map[string]any) string) {
		h := reviewHandler(t)
		h.appChannel = appchannel.NewManager()
		t.Cleanup(h.appChannel.Close)
		h.testHandlers = map[string]toolFunc{"launch_app": func(map[string]any) (*mcpgo.CallToolResult, error) { return toolText("launched") }}
		if android != nil {
			h.android = android
		}
		if err := h.OpenReview(filepath.Join(os.Getenv("SPYDER_DATA_DIR"), "review"), true); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); h.RunReview(ctx) }()
		t.Cleanup(func() { cancel(); <-done; h.CloseReview() })
		list := filepath.Join(t.TempDir(), "checklist.md")
		text := "# Room: review\n## Pass 1: Phone <!-- on=phone -->\n- [ ] Open the door → it is open <!-- r:door -->\n- [ ] Look around → it is nice <!-- r:look -->\n"
		checks := "app: com.example.room\nbuild: room | .build\nrestore: [{call: reset}]\nsteps:\n  door:\n    auto: " + script + "\n    fault: [{call: open}]\n"
		for path, s := range map[string]string{list: text, strings.TrimSuffix(list, ".md") + ".checks.yaml": checks} {
			if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		say := func(verb string, args map[string]any) string {
			t.Helper()
			res, err := h.Dispatch(localauth.WithTrusted(ctx), verb, args)
			if err != nil || res.IsError {
				t.Fatalf("%s: %v %s", verb, err, toolResultText(res))
			}
			return answerOf(t, verb, res)
		}
		a := openReviewed(t, h, deviceID)
		say("review_start", map[string]any{"app": "com.example.room", "checklist": list, "begin": true, "devices": map[string]any{"phone": name}})
		return h, a, list, say
	}
	// until follows the feed, as a client does, and not the clock.
	until := func(t *testing.T, say func(string, map[string]any) string, what string, ok func(review.DeviceView) bool) review.DeviceView {
		t.Helper()
		var f review.Feed
		for end := time.Now().Add(time.Minute); time.Now().Before(end); {
			if err := json.Unmarshal([]byte(say("review_watch", map[string]any{"epoch": f.Epoch, "after": float64(f.N), "wait_ms": 1000.0})), &f); err != nil {
				t.Fatal(err)
			}
			if len(f.Runs) == 1 && len(f.Runs[0].Devices) == 1 && ok(f.Runs[0].Devices[0]) {
				return f.Runs[0].Devices[0]
			}
		}
		t.Fatalf("never happened: %s\n%+v", what, f)
		return review.DeviceView{}
	}

	t.Run("lab phone", func(t *testing.T) {
		_, a, list, say := setup(t, "LabPhone", "LAB1", `[{call: open}, {expect: 'room | .door == "open"'}]`, nil)
		until(t, say, "the machine's step passes", func(d review.DeviceView) bool {
			return d.State == review.StateReport && d.Machine != nil && d.Machine.Passed == 1
		})
		tap := func(button string) {
			a.see(func() { a.taps = append(a.taps, map[string]any{"n": len(a.taps) + 1, "button": button}) })
		}
		tap("next")
		until(t, say, "the reviewer is on their step", func(d review.DeviceView) bool { return d.Step == "look" })
		tap("next")
		until(t, say, "the walk is over", func(d review.DeviceView) bool { return d.State == review.StateDone && d.Passed == 1 })
		if raw, _ := os.ReadFile(list); strings.Count(string(raw), "- [x]") != 2 {
			t.Errorf("the checklist:\n%s", raw)
		}
		a.see(func() {
			if a.loud || a.door != "shut" {
				t.Errorf("worked while audible: %v; put back: door %s", a.loud, a.door)
			}
		})
		say("review_close", map[string]any{"app": "com.example.room"})
		a.see(func() {
			if a.pill != "" || a.run != 0 {
				t.Errorf("the pill is still up: %q", a.pill)
			}
		})
	})

	t.Run("personal phone", func(t *testing.T) {
		phone := &changing{from: time.Now().Add(-time.Hour), act: device.Activity{ScreenOn: true, Unlocked: true, Foreground: "com.example.room", ForegroundKnown: true, ForegroundSupported: true, InputIdleKnown: true}}
		_, a, _, say := setup(t, "Phone", "SERIAL1", `[{call: open}, {expect: 'room | .door == "never"', within: 50s}]`, phone)
		until(t, say, "the pass begins", func(d review.DeviceView) bool { return d.State == review.StateMachine })
		for opened := false; !opened; time.Sleep(20 * time.Millisecond) {
			a.see(func() { opened = a.door == "open" })
		}
		d := until(t, say, "the pass gives the phone up", func(d review.DeviceView) bool {
			phone.mu.Lock()
			defer phone.mu.Unlock()
			phone.from = time.Now() // its owner is at it
			return d.State != review.StateMachine
		})
		if d.Machine == nil || !strings.Contains(d.Machine.Why, "you are using this device (it was touched)") || d.Machine.Failed != 0 {
			t.Errorf("%+v", d.Machine)
		}
		if got := say("review_status", map[string]any{"app": "com.example.room"}); !strings.Contains(got, "you are using this device") {
			t.Errorf("status does not say why: %s", got)
		}
		a.see(func() {
			if a.loud || a.door != "shut" {
				t.Errorf("worked while audible: %v; put back: door %s", a.loud, a.door)
			}
		})
	})
}

// answerOf is a review verb's own answer, after the warning that comes with
// every one that can carry an app's words.
func answerOf(t *testing.T, verb string, res *mcpgo.CallToolResult) string {
	t.Helper()
	texts := textOf(res)
	if !keptOutputTools[verb] {
		return strings.Join(texts, "\n")
	}
	if len(texts) != 2 || !strings.HasPrefix(texts[0], "[untrusted app output from dial-in peer ") {
		t.Errorf("%s: an app's words are not marked as such, with no app connected now: %q", verb, texts)
	}
	return texts[len(texts)-1]
}

// A stand-in that is there and cannot be read is refused: without it the
// review would go to the configured device, which is somebody's own.
func TestAStandInThatCannotBeReadIsRefused(t *testing.T) {
	for _, bad := range []any{"phone=LabPhone", []any{"phone=LabPhone"}, map[string]any{}, map[string]any{"phone": ""}, map[string]any{"phone": 7.0}, 3.0} {
		if m, err := standIns(map[string]any{"devices": bad}); err == nil {
			t.Errorf("%v was read as %v", bad, m)
		}
	}
	if m, err := standIns(map[string]any{}); err != nil || m != nil {
		t.Error(m, err)
	}
	if m, err := standIns(map[string]any{"devices": map[string]any{"phone": " LabPhone "}}); err != nil || m["phone"] != "LabPhone" {
		t.Error(m, err)
	}
}
