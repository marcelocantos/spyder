// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/review"
)

// Review mode: internal/review conducts a review of an app; this file is the
// daemon it runs in, and its verbs.

// How long review_watch waits for a change when it is not told, and at most.
const (
	reviewWatchWait = 25 * time.Second
	reviewWatchMax  = 28 * time.Second // under what the dispatch log calls slow
)

// OpenReview opens review mode's directory. conduct is for the one daemon
// that writes the data directory.
func (h *Handler) OpenReview(dir string, conduct bool) error {
	s, err := review.OpenService(&review.ServiceArgs{
		Dir: dir, Conduct: conduct,
		Link: review.NewHostLink(reviewHost{h}),
		Logf: func(format string, args ...any) { slog.Info(strings.TrimSpace(fmt.Sprintf(format, args...))) },
		Event: func(name string, data map[string]string) {
			h.publishNotification(notify.Event{Event: name, Data: data})
		},
	})
	if err == nil {
		h.review = s
	}
	return err
}

// RunReview conducts the open reviews until ctx ends and their apps have been
// let go.
func (h *Handler) RunReview(ctx context.Context) {
	if h.review != nil {
		h.review.Run(ctx)
	}
}

// CloseReview closes review mode's store, once RunReview has returned and no
// more verbs come in.
func (h *Handler) CloseReview() {
	if h.review == nil {
		return
	}
	if err := h.review.Close(); err != nil {
		slog.Error("review: closing its store", "error", err)
	}
}

// reviewHost is the daemon as the review's conductor sees it.
type reviewHost struct{ h *Handler }

type quietKey struct{}

// quietDispatch says a call is one of the conductor's polls.
func quietDispatch(ctx context.Context) bool { return ctx.Value(quietKey{}) != nil }

// Dispatch runs a verb as the owner, whose review it is.
func (r reviewHost) Dispatch(ctx context.Context, verb string, args map[string]any) (review.Answer, error) {
	ctx = localauth.WithTrusted(ctx)
	switch verb {
	case "app_state", "app_channel_list":
		ctx = context.WithValue(ctx, quietKey{}, true)
	}
	res, err := r.h.Dispatch(ctx, verb, args)
	if err != nil || res == nil {
		return review.Answer{}, err
	}
	a := review.Answer{IsError: res.IsError}
	for _, c := range res.Content {
		if t, ok := c.(mcpgo.TextContent); ok {
			a.Texts = append(a.Texts, t.Text)
		}
	}
	return a, nil
}

// reviewPhone is the one identity of an inventory entry's hardware; empty
// when the entry has none that lasts.
func reviewPhone(e inventory.Entry) review.Phone {
	switch e.Platform {
	case "ios":
		if e.IOSUUID != "" {
			return review.Phone{Platform: "ios", ID: e.IOSUUID}
		}
		return review.Phone{Platform: "ios", ID: e.IOSCoreDevice}
	case "android":
		if !inventory.StableAndroidID(e.AndroidSerial) {
			return review.Phone{} // a wireless address may be another phone's tomorrow
		}
		return review.Phone{Platform: "android", ID: e.AndroidSerial}
	}
	return review.Phone{Platform: e.Platform, ID: e.ExecutablePath}
}

// tailnetAttr is the inventory attribute that says which tailnet node a
// device is, so that an app that dials in over the tailnet is known to be on
// it. The value is the node's name, with or without the tailnet's domain.
const tailnetAttr = "tailnet"

// Known is the phone a reference names in the inventory.
func (r reviewHost) Known(ref string) (review.Phone, bool, error) {
	if r.h.inventory == nil {
		return review.Phone{}, false, nil
	}
	if node, ok := strings.CutPrefix(ref, appchannel.DialInTailnetPrefix); ok {
		return r.onTailnet(node)
	}
	e, ok, err := r.h.inventory.Resolve(ref)
	if err != nil || !ok {
		return review.Phone{}, false, err
	}
	p := reviewPhone(e)
	if p.ID == "" {
		// Its address must not be taken for a phone by the next one to look.
		return review.Phone{}, false, fmt.Errorf("the inventory has no lasting hardware id for %s", e.Alias)
	}
	return p, true, nil
}

// onTailnet is the phone whose entry has the node's name.
func (r reviewHost) onTailnet(node string) (found review.Phone, ok bool, err error) {
	node = strings.ToLower(strings.TrimSuffix(node, "."))
	host, _, _ := strings.Cut(node, ".")
	was := ""
	for _, e := range r.h.inventory.Entries() {
		name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(e.Attrs[tailnetAttr]), "."))
		if name == "" || name != node && name != host {
			continue
		}
		p := reviewPhone(e)
		if p.ID == "" {
			continue
		}
		if ok && p != found {
			return review.Phone{}, false, fmt.Errorf("the inventory gives %s and %s the same tailnet name", was, e.Alias)
		}
		found, ok, was = p, true, e.Alias
	}
	return found, ok, nil
}

func (r reviewHost) Personal(p review.Phone) bool { return r.h.isPersonal(p.ID) }

// Use looks at whether somebody is using a phone.
func (r reviewHost) Use(ctx context.Context, p review.Phone) (review.Use, error) {
	adapter, err := r.h.adapterFor(deviceTarget{Alias: p.ID, Platform: p.Platform, ID: p.ID})
	if err != nil {
		return review.Use{}, err
	}
	act, err := r.h.activityOf(ctx, adapter, p.ID)
	if err != nil {
		return review.Use{}, err
	}
	u := review.Use{Awake: act.InUse(), App: act.Foreground, Home: act.Home, AppKnown: act.ForegroundKnown, CanSay: act.ForegroundSupported}
	if act.InputIdleKnown {
		u.Touched = time.Now().Add(-act.InputIdle)
	}
	return u, nil
}

// ── the verbs ──────────────────────────────────────────────────────

func withoutContext(f contextToolFunc) toolFunc {
	return func(args map[string]any) (*mcpgo.CallToolResult, error) { return f(context.Background(), args) }
}

// reviewSays runs a verb whose answer is lines of text. What it had to say
// before it failed is part of the failure.
func (h *Handler) reviewSays(f func(s *review.Service) (string, error)) (*mcpgo.CallToolResult, error) {
	if h.review == nil {
		return toolErr("review mode is not available: its store could not be opened (see the daemon's log)")
	}
	text, err := f(h.review)
	if err != nil {
		return toolErr("%s", strings.TrimSpace(text+"\n"+err.Error()))
	}
	return toolText(text)
}

func (h *Handler) reviewShows(f func(s *review.Service) (any, error)) (*mcpgo.CallToolResult, error) {
	if h.review == nil {
		return toolErr("review mode is not available: its store could not be opened (see the daemon's log)")
	}
	v, err := f(h.review)
	if err != nil {
		return toolErr("%v", err)
	}
	return toolJSON(v)
}

// standIns is the devices argument. One that is there and cannot be read is
// refused: a stand-in that was not heard would send the review to the
// configured device, which may be its owner's own.
func standIns(args map[string]any) (map[string]string, error) {
	raw, given := args["devices"]
	if !given || raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil, errors.New(`devices must be an object of the checklist's word for each device and the device that plays it, as {"phone": "Lab Phone"}`)
	}
	out := make(map[string]string, len(m))
	for word, v := range m {
		name, ok := v.(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("devices: %q names no device", word)
		}
		out[word] = strings.TrimSpace(name)
	}
	return out, nil
}

func (h *Handler) handleReviewStart(args map[string]any) (*mcpgo.CallToolResult, error) {
	app, err := requireString(args, "app")
	if err != nil {
		return toolErr("%v", err)
	}
	devices, err := standIns(args)
	if err != nil {
		return toolErr("%v", err)
	}
	return h.reviewSays(func(s *review.Service) (string, error) {
		return s.Start(&review.StartArgs{App: app, Checklist: optString(args, "checklist"), Devices: devices,
			Fresh: optBoolArg(args, "fresh", false), Begin: optBoolArg(args, "begin", false), Quiet: optBoolArg(args, "quiet", false),
			Owner: optString(args, "owner"), Open: optString(args, "open")})
	})
}

func (h *Handler) handleReviewBegin(args map[string]any) (*mcpgo.CallToolResult, error) {
	app, err := requireString(args, "app")
	if err != nil {
		return toolErr("%v", err)
	}
	return h.reviewSays(func(s *review.Service) (string, error) { return s.Begin(app) })
}

func (h *Handler) handleReviewClose(args map[string]any) (*mcpgo.CallToolResult, error) {
	app, err := requireString(args, "app")
	if err != nil {
		return toolErr("%v", err)
	}
	return h.reviewSays(func(s *review.Service) (string, error) { return s.CloseRun(app) })
}

func (h *Handler) handleReviewStatusContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.reviewSays(func(s *review.Service) (string, error) { return s.Status(ctx, optString(args, "app")) })
}

func (h *Handler) handleReviewCheckContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	app, err := requireString(args, "app")
	if err != nil {
		return toolErr("%v", err)
	}
	devices, err := standIns(args)
	if err != nil {
		return toolErr("%v", err)
	}
	return h.reviewSays(func(s *review.Service) (string, error) {
		return s.Check(ctx, app, optString(args, "checklist"), devices)
	})
}

func (h *Handler) handleReviewProveContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	app, err := requireString(args, "app")
	if err != nil {
		return toolErr("%v", err)
	}
	devices, err := standIns(args)
	if err != nil {
		return toolErr("%v", err)
	}
	if len(devices) != 1 {
		return toolErr("review_prove works one lab phone: give devices exactly one, the checklist's word for it and the phone")
	}
	a := &review.ProveArgs{App: app, Checklist: optString(args, "checklist"), Only: optStringList(args, "steps"), Owner: optString(args, "owner")}
	for a.Device, a.Spyder = range devices {
	}
	return h.reviewSays(func(s *review.Service) (string, error) { return s.Prove(ctx, a) })
}

func (h *Handler) handleReviewRead(args map[string]any) (*mcpgo.CallToolResult, error) {
	app, run := optString(args, "app"), optNumber(args, "run")
	if app == "" && run == 0 {
		return toolErr("app or run is required")
	}
	return h.reviewShows(func(s *review.Service) (any, error) { return s.Read(app, run) })
}

func (h *Handler) handleReviewWatchContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	wait := reviewWatchWait
	if _, given := args["wait_ms"]; given {
		wait = min(max(time.Duration(optNumber(args, "wait_ms"))*time.Millisecond, 0), reviewWatchMax)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return h.reviewShows(func(s *review.Service) (any, error) {
		return s.Watch(ctx, optString(args, "epoch"), uint64(max(optNumber(args, "after"), 0)))
	})
}

func (h *Handler) handleReviewPress(args map[string]any) (*mcpgo.CallToolResult, error) {
	app, run := optString(args, "app"), optNumber(args, "run")
	if app == "" && run == 0 {
		return toolErr("app or run is required")
	}
	return h.reviewSays(func(s *review.Service) (string, error) {
		return s.Press(app, run, optString(args, "on"), optString(args, "button"), optString(args, "id"))
	})
}

func (h *Handler) handleReviewLookContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	app, run := optString(args, "app"), optNumber(args, "run")
	if app == "" && run == 0 {
		return toolErr("app or run is required")
	}
	return h.reviewShows(func(s *review.Service) (any, error) {
		return s.Look(ctx, app, run, optString(args, "on"), optString(args, "slice"))
	})
}

func reviewDefinitions() []mcpgo.Tool {
	app := mcpgo.WithString("app", mcpgo.Required(), mcpgo.Description("App under review: the bundle id its checklist is for. A development build with \".dev\" after it counts as the same app"))
	either := mcpgo.WithString("app", mcpgo.Description("App under review; its open run, or with none open its last. Give app or run"))
	run := mcpgo.WithNumber("run", mcpgo.Description("Run number, open or closed"))
	checklist := mcpgo.WithString("checklist", mcpgo.Description("Absolute path of the checklist, in place of the one review.json gives"))
	devices := mcpgo.WithObject("devices", mcpgo.Description("Stand-ins: the checklist's word for a device to the device that plays it, e.g. {\"phone\": \"LabPhone\"}. With any given, the run reaches those and no others"))
	owner := mcpgo.WithString("owner", mcpgo.Description("Reservation owner to work a reserved device as"))
	return []mcpgo.Tool{
		mcpgo.NewTool("review_start",
			mcpgo.WithDescription("Open a review of an app from its Markdown checklist. The daemon conducts it from then on, across restarts: it shows the app's review pill, walks the reviewer through the steps on each device, and ticks the checklist's boxes. An app has one open run at a time. See docs/review.md."),
			app, checklist, devices, owner,
			mcpgo.WithBoolean("fresh", mcpgo.Description("Clear every box in the checklist first")),
			mcpgo.WithBoolean("begin", mcpgo.Description("Do the machine's steps as soon as the app connects. On a personal device they wait until it is left alone, and stop when its owner uses it")),
			mcpgo.WithBoolean("quiet", mcpgo.Description("Speak nothing on the device; captions only")),
			mcpgo.WithString("open", mcpgo.Description("Bundle id of a build to open on the review's first device"))),
		mcpgo.NewTool("review_begin", mcpgo.WithDescription("Do the machine's steps of an app's open review as soon as its app is connected."), app),
		mcpgo.NewTool("review_close", mcpgo.WithDescription("Close an app's open review, once whatever a machine pass changed in the app has been put back. What was found stays readable with review_read."), app),
		mcpgo.NewTool("review_status", mcpgo.WithDescription("An app's open review in a few lines: where each device is, what the machine found, and what keeps a pill from being shown. Without app, every open review."),
			mcpgo.WithString("app", mcpgo.Description("App under review; default every open one"))),
		mcpgo.NewTool("review_check", mcpgo.WithDescription("Read an app's checklist and checks file as a review would, naming every fault with its line; add missing step ids; and, when the app is connected, hold the checks against what the app has."), app, checklist, devices),
		mcpgo.NewTool("review_prove", mcpgo.WithDescription("Prove the checks on one lab phone: each automatic step runs as written and must pass, then with its fault in place and must fail. Refuses a personal device. Takes as long as the checklist does twice over; ends with the app put back when its caller goes away."), app, checklist, owner,
			mcpgo.WithObject("devices", mcpgo.Required(), mcpgo.Description("Exactly one: the checklist's word for the device to the lab phone that plays it")),
			mcpgo.WithArray("steps", mcpgo.Description("Only these step ids"), mcpgo.Items(map[string]any{"type": "string"}))),
		mcpgo.NewTool("review_read", mcpgo.WithDescription("One review as JSON, open or closed: each device's place, and each step with its verdict, who gave it and what the checks saw."), either, run),
		mcpgo.NewTool("review_watch", mcpgo.WithDescription("Every open review as JSON {epoch, n, runs}, once it differs from what the caller has. Give back the last epoch and n to wait for the next change; without them it answers at once. It is how things stand, not a list of events, so a caller that was away has missed nothing."),
			mcpgo.WithString("epoch", mcpgo.Description("epoch of the last answer")),
			mcpgo.WithNumber("after", mcpgo.Description("n of the last answer")),
			mcpgo.WithNumber("wait_ms", mcpgo.Description("How long to wait for a change (default 25000, at most 28000)"))),
		mcpgo.NewTool("review_press", mcpgo.WithDescription("Press a button of a device's review pill for its reviewer: back, repeat, skip or end. next is refused: only the reviewer, on the device, passes a step."), either, run,
			mcpgo.WithString("on", mcpgo.Required(), mcpgo.Description("The device, by the checklist's word for it")),
			mcpgo.WithString("button", mcpgo.Required(), mcpgo.Description("back, repeat, skip or end")),
			mcpgo.WithString("id", mcpgo.Required(), mcpgo.Description("The caller's own id for this press; the same id twice is one press"))),
		mcpgo.NewTool("review_look", mcpgo.WithDescription("Look at the app under review on a device: one of its state slices, or without one a screenshot saved to a file."), either, run,
			mcpgo.WithString("on", mcpgo.Description("The device, by the checklist's word for it; default the first with the app connected")),
			mcpgo.WithString("slice", mcpgo.Description("State slice to read"))),
	}
}
