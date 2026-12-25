// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/inventory"
)

// Phone is one piece of hardware: its platform and the id spyder's adapters
// take. Two names mean one phone exactly when they resolve to one Phone, so
// it is what a device's sound is locked under and what a session is matched
// by. The zero Phone is no phone.
type Phone struct{ Platform, ID string }

func (p Phone) String() string { return p.Platform + "-" + p.ID }

// ErrUnpinned says a name is not the name of exactly one phone.
var ErrUnpinned = errors.New("it does not name exactly one device")

// AppSession is one live app-channel session of the game.
type AppSession struct {
	ID string
	// Device is the device as spyder's listener names it (its id).
	Device string
	// Phone is the hardware the app is on; zero when spyder cannot say, as
	// for an app that dialled in from an address no inventory entry names.
	Phone Phone
	// Bundle is the app's own id, which a development build's may differ in.
	Bundle string
	// DialIn says the app connected to spyder on its own, as a build the
	// reviewer opened by hand does. Spyder mutes such an app at the first
	// call it carries to it, taking the caller for a lab run.
	DialIn bool
}

// AppState is the game's `review` state slice (docs/review.md, "What the app offers").
type AppState struct {
	Boot        string `json:"boot"`
	Run         int64  `json:"run"`
	Active      bool   `json:"active"`
	Seq         uint64 `json:"seq"`
	Speech      string `json:"speech"`
	SpeechError string `json:"speech_error"`
	VolumeZero  bool   `json:"volume_zero"`
	Caption     bool   `json:"caption"`
	Pill        string `json:"pill"`
	TapCount    uint64 `json:"tap_count"`
	Taps        []struct {
		N      uint64 `json:"n"`
		Button string `json:"button"`
		Seq    uint64 `json:"seq"`
	} `json:"taps"`
}

// Use is what a device shows of the person who has it.
type Use struct {
	// Awake: the screen is on and unlocked.
	Awake bool
	// App is the app in front, when AppKnown and not Home.
	App      string
	Home     bool
	AppKnown bool
	// CanSay is false on a platform that never says what is in front or
	// when it was touched.
	CanSay bool
	// Touched is when the device last had input; zero when it did not say.
	Touched time.Time
}

// Link is the conductor's way to the game: spyder's app channel.
type Link interface {
	// Sessions lists the live sessions of the app.
	Sessions(ctx context.Context, app string) ([]AppSession, error)
	// Identify is the one phone a name means: an inventory alias, a hardware
	// id, or the name or model of one connected device. A name that means no
	// phone, or could mean two, is an error wrapping ErrUnpinned.
	Identify(ctx context.Context, name string) (Phone, error)
	// Personal says somebody uses the phone as their own.
	Personal(p Phone) bool
	// Use looks at whether somebody is using the phone now.
	Use(ctx context.Context, p Phone) (Use, error)
	// State reads the `review` slice.
	State(ctx context.Context, session string) (AppState, error)
	// Call invokes review_state or review_step; both answer with the slice.
	Call(ctx context.Context, session, method string, params map[string]any) (AppState, error)
	// Ready reports whether a call to an app would be let through, without
	// an app to call.
	Ready(ctx context.Context) error
	// The machine pass works the app and its device through spyder's verbs.
	Verbs
}

// Answer is what a verb answered: its text items, in order.
type Answer struct {
	Texts   []string
	IsError bool
}

// Host is the daemon the conductor runs in.
type Host interface {
	// Dispatch runs one of spyder's verbs, as its own dispatch does.
	Dispatch(ctx context.Context, verb string, args map[string]any) (Answer, error)
	// Known is the phone an alias, a hardware id or a dial-in id names in
	// the inventory. ok is false when it names none; an error says that it
	// names more than one.
	Known(ref string) (p Phone, ok bool, err error)
	Personal(p Phone) bool
	Use(ctx context.Context, p Phone) (Use, error)
}

// How long the list of connected devices is trusted, and how soon after one
// ask it may be asked again. It is asked only for a configured name the
// inventory does not hold: listing wakes phones on Wi-Fi.
const (
	namesTTL   = 30 * time.Second
	namesRetry = 10 * time.Second
)

// HostLink reaches the game through the daemon's own verbs.
type HostLink struct {
	Host
	now     func() time.Time // the clock (a test sets it)
	mu      sync.Mutex       // guards the fields below: sessions are attended in parallel
	listed  []connected
	listedT time.Time
	// listTry is when the devices were last asked for, successfully or not.
	listTry time.Time
	// asking is set while one caller is asking for the devices; the others
	// use what is known and are not held up behind the slow call.
	asking bool
}

// connected is one row of spyder's list of connected devices.
type connected struct {
	UUID     string `json:"uuid"`
	Platform string `json:"platform"`
	Name     string `json:"name"`
	Alias    string `json:"alias"`
	Model    string `json:"model"`
}

// NewHostLink returns the conductor's link to the daemon it runs in.
func NewHostLink(h Host) *HostLink { return &HostLink{Host: h, now: time.Now} }

// untrustedLabel opens spyder's warning item (internal/mcp,
// frameUntrustedAppOutput).
const untrustedLabel = "[untrusted app output from dial-in peer "

// Ask calls one spyder verb and decodes its answer: JSON as data, anything
// else as text.
func (l *HostLink) Ask(ctx context.Context, verb string, args map[string]any, wait time.Duration) (any, error) {
	text, err := l.tool(ctx, verb, args, wait)
	if err != nil {
		return nil, err
	}
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		return text, nil
	}
	return v, nil
}

// tool calls one spyder tool and returns the text of its answer.
//
// The daemon takes a call whose deadline passed and whose handler is still
// at work for a wedge in itself, and restarts. An app in the background
// answers nothing for as long as it is there, and is no such thing: when the
// wait is over the call is cancelled, as by a caller that went away.
func (l *HostLink) tool(ctx context.Context, name string, args map[string]any, wait time.Duration) (string, error) {
	bounded, stop := context.WithTimeout(ctx, wait)
	defer stop()
	call, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(bounded, cancel)()
	out, err := l.Dispatch(call, name, args)
	if err != nil || out.IsError {
		if bounded.Err() != nil {
			return "", fmt.Errorf("spyder %s: %w", name, bounded.Err())
		}
	}
	if err != nil {
		return "", fmt.Errorf("spyder %s: %w", name, err)
	}
	text := ""
	for i, t := range out.Texts {
		// Before the words of an app that dialled in, spyder puts an item
		// of its own that warns an agent to treat them as data. Nothing
		// here is taken as an instruction: the answer is the next item.
		if i == 0 && len(out.Texts) > 1 && strings.HasPrefix(t, untrustedLabel) {
			continue
		}
		text = t
		break
	}
	if out.IsError {
		return "", fmt.Errorf("spyder %s: %s", name, quoted(text)) // the app may have chosen it
	}
	return text, nil
}

// maxShown bounds how much of an app's own words one line carries.
const maxShown = 300

// quoted is text an app had a hand in, as a log or status line carries it:
// quoted, so it cannot pass for a line of the conductor's or drive the
// terminal, and short.
func quoted(s string) string {
	if len(s) <= maxShown {
		return strconv.Quote(s)
	}
	cut := maxShown
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%q (cut, %d bytes in all)", s[:cut], len(s))
}

func (l *HostLink) Sessions(ctx context.Context, app string) ([]AppSession, error) {
	text, err := l.tool(ctx, "app_channel_list", map[string]any{}, 5*time.Second)
	if err != nil {
		return nil, err
	}
	var list struct {
		Listeners []struct {
			DeviceID string `json:"device_id"`
			BundleID string `json:"bundle_id"`
			Sessions []struct {
				SessionID string `json:"session_id"`
				Transport string `json:"transport"`
			} `json:"sessions"`
		} `json:"listeners"`
	}
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return nil, fmt.Errorf("spyder app_channel_list: %w", err)
	}
	var out []AppSession
	for _, ln := range list.Listeners {
		// A development build installed beside the store app carries the
		// app's id with ".dev" after it (a common identity for one).
		if ln.BundleID != app && ln.BundleID != app+".dev" {
			continue
		}
		for _, s := range ln.Sessions {
			as := AppSession{ID: s.SessionID, Device: ln.DeviceID, Bundle: ln.BundleID, DialIn: s.Transport == "dial-in"}
			as.Phone = l.phoneOf(ln.DeviceID)
			out = append(out, as)
		}
	}
	return out, nil
}

// phoneOf is the phone a session is on. Spyder names a session it started by
// the hardware id its adapter took, so one the inventory does not hold is
// still a phone; an address an app dialled in from is not.
func (l *HostLink) phoneOf(device string) Phone {
	p, ok, err := l.Known(device)
	if err != nil {
		return Phone{} // two entries claim it: nothing says which
	}
	if ok {
		return p
	}
	if appchannel.IsDialInDevice(device) {
		return Phone{}
	}
	e := inventory.ClassifyRaw(device)
	if e.Platform == "android" && !inventory.StableAndroidID(device) {
		return Phone{} // an address: it may be a phone known by its serial too
	}
	return Phone{Platform: e.Platform, ID: device}
}

// Identify asks the inventory first, which knows a phone whether or not it is
// connected, and then the connected devices. A model, or a device's own name,
// is a name for a phone only while exactly one connected device has it.
func (l *HostLink) Identify(ctx context.Context, name string) (Phone, error) {
	if strings.TrimSpace(name) == "" {
		return Phone{}, fmt.Errorf("no device is named: %w", ErrUnpinned)
	}
	if p, ok, err := l.Known(name); err != nil {
		return Phone{}, fmt.Errorf("%w: %w", ErrUnpinned, err)
	} else if ok {
		return p, nil
	}
	if appchannel.IsDialInDevice(name) {
		return Phone{}, fmt.Errorf("%s is an address, and no inventory entry has it as its tailnet name: %w", quoted(name), ErrUnpinned)
	}
	var found Phone
	for _, d := range l.connected(ctx, name) {
		if !d.is(name) {
			continue
		}
		p := l.phoneOf(d.UUID)
		if p == (Phone{}) || d.UUID == "" {
			return Phone{}, fmt.Errorf("%s: %w", quoted(name), ErrUnpinned)
		}
		if found != (Phone{}) && found != p {
			return Phone{}, fmt.Errorf("%s is the name of two connected devices: %w", quoted(name), ErrUnpinned)
		}
		found = p
	}
	if found == (Phone{}) {
		return Phone{}, fmt.Errorf("spyder knows no device %s: %w", quoted(name), ErrUnpinned)
	}
	return found, nil
}

func (d connected) is(name string) bool {
	for _, n := range []string{d.UUID, d.Name, d.Alias, d.Model} {
		if n != "" && strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// connected is the list of connected devices, read again when it is old, and
// sooner for a name it does not hold. A list that cannot be read leaves the
// one already held only until that is old: a name on it might by then be two.
func (l *HostLink) connected(ctx context.Context, name string) []connected {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	known := false
	for _, d := range l.listed {
		known = known || d.is(name)
	}
	expired := now.Sub(l.listedT) > namesTTL
	if (expired || !known) && !l.asking && now.Sub(l.listTry) >= namesRetry {
		l.listTry, l.asking = now, true
		l.mu.Unlock()
		text, err := l.tool(ctx, "devices", map[string]any{}, 15*time.Second)
		var devs []connected
		if err == nil {
			err = json.Unmarshal([]byte(text), &devs)
		}
		l.mu.Lock()
		l.asking = false
		if err == nil {
			l.listed, l.listedT = devs, l.now()
		}
	}
	if l.now().Sub(l.listedT) > namesTTL+namesRetry {
		return nil
	}
	return l.listed
}

func (l *HostLink) State(ctx context.Context, session string) (AppState, error) {
	// A bounded read: an app in the background answers nothing until it
	// comes back, and the conductor must notice that it went quiet.
	text, err := l.tool(ctx, "app_state", map[string]any{"session_id": session, "slice": "review"}, 2*time.Second)
	if err != nil {
		return AppState{}, err
	}
	var st AppState
	if err := json.Unmarshal([]byte(text), &st); err != nil {
		return AppState{}, fmt.Errorf("the app's review slice: %s", quoted(err.Error()))
	}
	if st.Boot == "" {
		return AppState{}, errors.New("the app has no review slice (its build has no review mode)")
	}
	return st, nil
}

// Ready makes the call that shows the pill, to a session that cannot be. The
// answer that there is no such session comes from an app channel that works.
func (l *HostLink) Ready(ctx context.Context) error {
	_, err := l.Call(ctx, "review-self-check", "review_state", map[string]any{"run": 0})
	if err == nil {
		return errors.New("spyder answered for an app that is not there")
	}
	if strings.Contains(err.Error(), "no such session") {
		return nil
	}
	return err
}

func (l *HostLink) Call(ctx context.Context, session, method string, params map[string]any) (AppState, error) {
	text, err := l.tool(ctx, "app_call", map[string]any{"session_id": session, "method": method, "params": params, "timeout_ms": 4000.0}, 6*time.Second)
	if err != nil {
		return AppState{}, err
	}
	var out struct {
		Result AppState `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return AppState{}, fmt.Errorf("the app's answer to %s: %s", method, quoted(err.Error()))
	}
	return out.Result, nil
}
