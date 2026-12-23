// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"unicode"
)

// Spoken commentary (docs/commentary.md). A dev build that was told to listen
// pushes its microphone audio over the app channel; spyder carries it to
// whoever on this Mac turns it into words. Spyder neither transcribes nor
// holds a speech key: it is the road, and CommentaryStream is its far end.
//
// App → spyder pushes:
const (
	// PushMic: {seq, t_ms, pcm: bin} — a tenth of a second of 16 kHz mono
	// signed 16-bit PCM. seq counts frames from the start of the listen.
	PushMic = "mic"
	// PushMicState: {state, source, rate, frame_ms, wall_ms, error} — the
	// listen started, stopped, or could not start.
	PushMicState = "mic_state"
	// PushMicContext: {t_ms, state} — the game's own state slice, once a
	// second while speech is going out.
	PushMicContext = "mic_context"
	// PushMicSpeech: {on, t_ms} — the app's voice detector heard speech
	// start (its audio follows, from a moment before) or stop. Between
	// stops and starts nothing is sent: silence costs nothing.
	PushMicSpeech = "mic_speech"
)

// Commentary event kinds.
const (
	CommentaryState   = "state"
	CommentaryAudio   = "audio"
	CommentaryContext = "context"
	CommentarySpeech  = "speech"
)

// maxMicFrameBytes bounds one audio frame: a second of 48 kHz stereo 16-bit.
// The engine sends 3200 bytes; anything past this is not commentary.
const maxMicFrameBytes = 192000

// commentaryKeepBytes bounds what the stream remembers for a reader that is
// away (the transcriber restarting): about two minutes of one app's audio.
// Past it the oldest events are dropped and the reader is told how many.
const commentaryKeepBytes = 4 << 20

// commentaryEventOverhead is what an event without audio counts for.
const commentaryEventOverhead = 256

// maxMicContextBytes bounds the game state one mic_context push carries: it
// becomes a line under a note, and it is kept in the same bounded stream as
// the audio. An app channel frame may be 16 MiB; a state past this bound is
// dropped.
const maxMicContextBytes = 16 << 10

// maxAppTextBytes bounds each string an app says about itself or its
// listen (its name, its version, a state, an error). They reach notes in an
// agent's thread and notices on the Mac.
const maxAppTextBytes = 200

// MaxLeaseTTLMS is the longest "heard" lease spyder passes on, whatever the
// caller asks: the app honours no more.
const MaxLeaseTTLMS = 10000

// OwnerOnly reports whether an app method is one only this Mac's owner may
// call. The commentary methods open a microphone (commentary_heard), undo or
// set the owner's mute (commentary_set) and put audio of the caller's
// choosing on the way to an agent's thread (commentary_feed), so no generic
// passthrough (app_call, app_calls_batch, app_exec) reaches them for a
// caller that has not shown the daemon's local credential. The whole
// prefix is closed, so a commentary method added later starts closed.
func OwnerOnly(method string) bool { return strings.HasPrefix(method, "commentary_") }

type ownerKey struct{}

// WithOwner marks ctx as a call made for this Mac's owner: the caller
// showed the daemon's local credential (localauth.Trusted). Session.Call
// refuses an OwnerOnly method under any other context.
func WithOwner(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerKey{}, true)
}

func ownerCall(ctx context.Context) bool {
	v, _ := ctx.Value(ownerKey{}).(bool)
	return v
}

// ownerOnlyRefusal is why Call will not send method on this session under
// ctx, or nil.
func (s *Session) ownerOnlyRefusal(ctx context.Context, method string) error {
	if !OwnerOnly(method) {
		return nil
	}
	if !ownerCall(ctx) {
		return &RPCError{Code: ErrCodeOwnerOnly, Message: fmt.Sprintf(
			"%q is for this Mac's owner: only a caller that shows the daemon's local credential (X-Spyder-Local-Auth, as the spyder CLI does) may call it", method)}
	}
	if s.commentary == nil {
		// Its microphone would open and its audio would be dropped here.
		return &RPCError{Code: ErrCodeOwnerOnly, Message: fmt.Sprintf(
			"%q refused: spyder takes commentary only from a loopback listener or a tailnet dial-in, and this session is neither", method)}
	}
	return nil
}

// plainText is s as short plain text on one line: control and formatting
// characters (line breaks, bidi overrides, zero-width marks) become spaces,
// runs of space collapse, and the result is cut to max bytes on a rune
// boundary.
func plainText(s string, max int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) || r == unicode.ReplacementChar {
			return ' '
		}
		return r
	}, s)), " ")
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// CommentaryEvent is one thing an app said about its listen, as a reader of
// the stream sees it. N orders events within one daemon run (Epoch).
type CommentaryEvent struct {
	N    uint64 `json:"n"`
	Kind string `json:"kind"`

	// Which app, on which device.
	Session    string `json:"session"`
	Device     string `json:"device,omitempty"`
	BundleID   string `json:"bundle_id,omitempty"`
	AppName    string `json:"app_name,omitempty"`
	AppVersion string `json:"app_version,omitempty"`

	// state
	State   string `json:"state,omitempty"` // ready | opening | listening | off | denied | error
	Source  string `json:"source,omitempty"`
	Rate    int    `json:"rate,omitempty"`
	WallMS  int64  `json:"wall_ms,omitempty"`
	Error   string `json:"error,omitempty"`
	Dropped uint64 `json:"dropped,omitempty"` // audio frames refused since the last state

	// speech
	On bool `json:"on,omitempty"`

	// audio (PCM is base64 in JSON) and context
	Seq   uint64 `json:"seq,omitempty"`
	TMS   int64  `json:"t_ms,omitempty"`
	PCM   []byte `json:"pcm,omitempty"`
	Value any    `json:"value,omitempty"`

	// cost is what the event counts for in the stream's bound besides its
	// audio: the packed size of a context's state.
	cost int
}

// size is what the event counts for in the stream's bound.
func (ev *CommentaryEvent) size() int {
	return len(ev.PCM) + ev.cost + commentaryEventOverhead
}

// CommentaryStream is the ordered record of commentary events from every
// session, kept in memory and bounded. Readers poll After and wait on Changed.
type CommentaryStream struct {
	epoch string

	mu      sync.Mutex
	events  []CommentaryEvent
	bytes   int
	next    uint64
	changed chan struct{}
	// listening is the sessions whose last state was not off (ready,
	// opening or listening), so a session that drops is closed for the
	// reader.
	listening map[string]CommentaryEvent
}

func newCommentaryStream() *CommentaryStream {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return &CommentaryStream{epoch: hex.EncodeToString(b[:]), next: 1,
		changed: make(chan struct{}), listening: map[string]CommentaryEvent{}}
}

// Epoch names this daemon run. A reader whose cursor came from another epoch
// starts again from 0.
func (c *CommentaryStream) Epoch() string { return c.epoch }

func (c *CommentaryStream) add(ev CommentaryEvent) {
	c.mu.Lock()
	ev.N = c.next
	c.next++
	c.events = append(c.events, ev)
	c.bytes += ev.size()
	for c.bytes > commentaryKeepBytes && len(c.events) > 1 {
		c.bytes -= c.events[0].size()
		c.events = c.events[1:]
	}
	if ev.Kind == CommentaryState {
		if ev.State == "ready" || ev.State == "opening" || ev.State == "listening" {
			c.listening[ev.Session] = ev
		} else {
			delete(c.listening, ev.Session)
		}
	}
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

// After returns the events after cursor n, how many between n and the oldest
// kept were lost, and a channel closed at the next event.
func (c *CommentaryStream) After(n uint64) (events []CommentaryEvent, lost uint64, changed <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.events) > 0 && c.events[0].N > n+1 {
		lost = c.events[0].N - n - 1
	}
	for i, ev := range c.events {
		if ev.N > n {
			events = append([]CommentaryEvent(nil), c.events[i:]...)
			break
		}
	}
	return events, lost, c.changed
}

// Wait blocks until an event after n exists or ctx ends.
func (c *CommentaryStream) Wait(ctx context.Context, n uint64) ([]CommentaryEvent, uint64, error) {
	for {
		events, lost, changed := c.After(n)
		if len(events) > 0 || lost > 0 {
			return events, lost, nil
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-changed:
		}
	}
}

// Commentary is the manager's commentary stream.
func (m *Manager) Commentary() *CommentaryStream { return m.commentary }

func (s *Session) commentaryEvent(kind string) CommentaryEvent {
	ev := CommentaryEvent{Kind: kind, Session: s.ID, BundleID: plainText(s.BundleID(), maxAppTextBytes)}
	if s.listener != nil {
		ev.Device = s.listener.Key.DeviceID
	}
	if s.DialIn {
		ev.Device = s.Peer
	}
	if h := s.HelloInfo(); h != nil {
		ev.AppName, ev.AppVersion = plainText(h.AppName, maxAppTextBytes), plainText(h.AppVersion, maxAppTextBytes)
	}
	// Audio that was not a microphone's says so on every event, so a reader
	// that joins mid-listen cannot take it for speech.
	if src, _ := s.micSource.Load().(string); src != "" && src != "mic" {
		ev.Source = src
	}
	return ev
}

// handleCommentaryPush files a mic / mic_state / mic_context push. It reports
// whether the method was one of them.
func (s *Session) handleCommentaryPush(env *Envelope) bool {
	c := s.commentary
	switch env.Method {
	case PushMic:
		s.noteProgress()
		var p struct {
			Seq uint64 `msgpack:"seq"`
			TMS int64  `msgpack:"t_ms"`
			PCM []byte `msgpack:"pcm"`
		}
		if c == nil || UnpackParams(env.Params, &p) != nil || len(p.PCM) == 0 || len(p.PCM) > maxMicFrameBytes {
			s.micDropped.Add(1)
			return true
		}
		ev := s.commentaryEvent(CommentaryAudio)
		ev.Seq, ev.TMS, ev.PCM = p.Seq, p.TMS, p.PCM
		c.add(ev)
	case PushMicState:
		s.noteProgress()
		var p struct {
			State  string `msgpack:"state"`
			Source string `msgpack:"source"`
			Rate   int    `msgpack:"rate"`
			WallMS int64  `msgpack:"wall_ms"`
			Error  string `msgpack:"error"`
		}
		if c == nil || UnpackParams(env.Params, &p) != nil {
			return true
		}
		p.State, p.Source, p.Error = plainText(p.State, maxAppTextBytes), plainText(p.Source, maxAppTextBytes), plainText(p.Error, maxAppTextBytes)
		s.micSource.Store(p.Source)
		ev := s.commentaryEvent(CommentaryState)
		ev.State, ev.Source, ev.Rate, ev.WallMS, ev.Error = p.State, p.Source, p.Rate, p.WallMS, p.Error
		ev.Dropped = s.micDropped.Swap(0)
		slog.Info("appchannel: commentary", "session_id", s.ID, "bundle_id", ev.BundleID, "state", p.State, "source", p.Source)
		c.add(ev)
	case PushMicSpeech:
		s.noteProgress()
		var p struct {
			On  bool  `msgpack:"on"`
			TMS int64 `msgpack:"t_ms"`
		}
		if c == nil || UnpackParams(env.Params, &p) != nil {
			return true
		}
		ev := s.commentaryEvent(CommentarySpeech)
		ev.On, ev.TMS = p.On, p.TMS
		c.add(ev)
	case PushMicContext:
		var p struct {
			TMS   int64 `msgpack:"t_ms"`
			State any   `msgpack:"state"`
		}
		if c == nil || len(env.Params) > maxMicContextBytes || UnpackParams(env.Params, &p) != nil {
			return true
		}
		ev := s.commentaryEvent(CommentaryContext)
		ev.TMS, ev.Value, ev.cost = p.TMS, jsonSafe(p.State), len(env.Params)
		c.add(ev)
	default:
		return false
	}
	return true
}

// commentaryClosed ends the listen of a session that went away mid-sentence,
// so a reader files what it has instead of waiting for audio that will not
// come.
func (s *Session) commentaryClosed() {
	c := s.commentary
	if c == nil {
		return
	}
	c.mu.Lock()
	last, was := c.listening[s.ID]
	c.mu.Unlock()
	if !was {
		return
	}
	ev := s.commentaryEvent(CommentaryState)
	ev.State, ev.Source, ev.Rate, ev.Error = "off", last.Source, last.Rate, "the app's connection to spyder closed"
	c.add(ev)
}

// jsonSafe makes a msgpack-decoded value encodable as JSON: msgpack maps may
// decode with non-string keys.
func jsonSafe(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = jsonSafe(e)
		}
		return x
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			if ks, ok := k.(string); ok {
				out[ks] = jsonSafe(e)
			}
		}
		return out
	case []any:
		for i, e := range x {
			x[i] = jsonSafe(e)
		}
		return x
	}
	return v
}
