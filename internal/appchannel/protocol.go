// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package appchannel implements spyder's bidirectional RPC channel
// to running apps. Wire format is length-prefixed MessagePack frames
// carrying a JSON-RPC-shaped envelope: {id, method, params} requests
// (either direction), {id, result|error} responses, and {method,
// params} async pushes (id omitted).
//
// Apps connect to a per-session TCP listener (see Manager.Start), send
// a Hello as their first message, then service requests dispatched by
// spyder's RPC layer. Apps also push log/perf/event messages without
// waiting for spyder to ask. (🎯T75.)
package appchannel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

// MaxFrameBytes caps any single frame on the wire to prevent runaway
// allocations from a malformed or hostile peer.
const MaxFrameBytes = 16 * 1024 * 1024

// frameReadChunk is how much of a frame body ReadFrame allocates ahead of
// the bytes actually received.
const frameReadChunk = 64 * 1024

// Standard error codes, JSON-RPC-flavoured. App handlers may return
// their own codes; these are the ones spyder's framework emits.
const (
	ErrCodeParse          = -32700
	ErrCodeInvalidRequest = -32600
	ErrCodeMethodNotFound = -32601
	ErrCodeInvalidParams  = -32602
	ErrCodeInternal       = -32603
	ErrCodeNotConnected   = -32000 // app never sent Hello or has dropped
	ErrCodeUnsupported    = -32001 // method not in app's Hello capabilities
	ErrCodeTimeout        = -32002 // app didn't respond within deadline
	ErrCodeFrameTooLarge  = -32003 // peer sent a frame larger than MaxFrameBytes
	ErrCodeOwnerOnly      = -32004 // the method is for the Mac's owner, or the route is not trusted for it
	ErrCodePeerUnproved   = -32005 // the app's own: this spyder has not proved it is the one the build trusts (peerproof.go)
)

// Envelope is the on-wire shape. ID 0 means "no id" (push message).
// Exactly one of Method or Result/Error is meaningful on a given
// envelope; the decoder doesn't enforce that — handlers do.
type Envelope struct {
	ID     uint64             `msgpack:"id,omitempty"`
	Method string             `msgpack:"method,omitempty"`
	Params msgpack.RawMessage `msgpack:"params,omitempty"`
	Result msgpack.RawMessage `msgpack:"result,omitempty"`
	Error  *RPCError          `msgpack:"error,omitempty"`
}

// RPCError is the structured error payload.
type RPCError struct {
	Code    int                `msgpack:"code"`
	Message string             `msgpack:"message"`
	Data    msgpack.RawMessage `msgpack:"data,omitempty"`
}

// Error implements error.
func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// IsRequest reports whether the envelope is a request (has Method and ID).
func (e *Envelope) IsRequest() bool { return e.Method != "" && e.ID != 0 }

// IsPush reports whether the envelope is an async push (has Method, no ID).
func (e *Envelope) IsPush() bool { return e.Method != "" && e.ID == 0 }

// IsResponse reports whether the envelope is a response (has ID, no Method).
func (e *Envelope) IsResponse() bool { return e.Method == "" && e.ID != 0 }

// WriteFrame writes a single length-prefixed MessagePack frame to w.
// The 4-byte length is little-endian; the body is the MessagePack
// encoding of env.
func WriteFrame(w io.Writer, env *Envelope) error {
	body, err := encodeFrameBody(env)
	if err != nil {
		return err
	}
	return writeFrameBody(w, body)
}

// Validate the complete frame before touching a session's writer or socket.
// Local encoding/size failures leave the stream usable for the next request.
func encodeFrameBody(env *Envelope) ([]byte, error) {
	body, err := msgpack.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("appchannel: marshal: %w", err)
	}
	if len(body) > MaxFrameBytes {
		return nil, fmt.Errorf("appchannel: outgoing frame %d bytes exceeds max %d", len(body), MaxFrameBytes)
	}
	return body, nil
}

// Only I/O remains after encodeFrameBody succeeds. Any failure here may have
// written a partial frame, so a session must discard its socket on error.
func writeFrameBody(w io.Writer, body []byte) error {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return fmt.Errorf("appchannel: write length: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("appchannel: write body: %w", err)
	}
	return nil
}

// ReadFrame reads the next length-prefixed MessagePack frame from r
// and decodes it into an Envelope. Returns io.EOF when r is closed
// between frames; an unexpected EOF mid-frame is reported as a wrapped
// io.ErrUnexpectedEOF.
func ReadFrame(r io.Reader) (*Envelope, error) {
	return ReadFrameLimit(r, MaxFrameBytes)
}

// ReadFrameLimit is ReadFrame with a tighter size cap (never above
// MaxFrameBytes).
func ReadFrameLimit(r io.Reader, limit uint32) (*Envelope, error) {
	limit = min(limit, MaxFrameBytes)
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("appchannel: short frame header: %w", err)
		}
		return nil, err
	}
	length := binary.LittleEndian.Uint32(hdr[:])
	if length > limit {
		return nil, fmt.Errorf("appchannel: frame %d bytes exceeds max %d (code %d)",
			length, limit, ErrCodeFrameTooLarge)
	}
	// Grow the body as bytes arrive rather than trusting the prefix: a peer
	// that sends four bytes and stalls must not pin MaxFrameBytes of heap.
	body := make([]byte, 0, min(int(length), frameReadChunk))
	for len(body) < int(length) {
		n := min(int(length)-len(body), frameReadChunk)
		start := len(body)
		body = slices.Grow(body, n)[:start+n] // no per-chunk temporary
		if _, err := io.ReadFull(r, body[start:]); err != nil {
			return nil, fmt.Errorf("appchannel: short frame body (want %d): %w", length, err)
		}
	}
	var env Envelope
	if err := msgpack.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("appchannel: decode envelope: %w (code %d)", err, ErrCodeParse)
	}
	return &env, nil
}

// PackParams marshals an arbitrary value as a RawMessage suitable for
// the Params or Result fields. Convenience wrapper around msgpack.Marshal.
func PackParams(v any) (msgpack.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	b, err := msgpack.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("appchannel: pack params: %w", err)
	}
	return b, nil
}

// UnpackParams unmarshals a RawMessage into dst. dst should be a
// pointer. Returns nil if raw is empty (caller can use the dst zero
// value).
func UnpackParams(raw msgpack.RawMessage, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := msgpack.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("appchannel: unpack params: %w", err)
	}
	return nil
}

// SliceDescriptor names one state slice the app exposes, optionally
// with a representative example payload. Wire-compatible with both
// the bare-string form ("scene") and the struct form ({name: "scene",
// example: {...}}) — apps that don't volunteer an example send a
// plain string and DecodeMsgpack lifts it into a name-only descriptor.
type SliceDescriptor struct {
	Name    string `msgpack:"name" json:"name"`
	Example any    `msgpack:"example,omitempty" json:"example,omitempty"`
}

// DecodeMsgpack accepts either a string (legacy / minimal apps) or a
// map (apps that volunteer an example). Lets Hello carry a mixed list.
func (d *SliceDescriptor) DecodeMsgpack(dec *msgpack.Decoder) error {
	code, err := dec.PeekCode()
	if err != nil {
		return err
	}
	if msgpcode.IsString(code) {
		s, err := dec.DecodeString()
		if err != nil {
			return err
		}
		d.Name = s
		return nil
	}
	// Map form: decode into a map and pull out name / example.
	m, err := dec.DecodeMap()
	if err != nil {
		return err
	}
	if v, ok := m["name"].(string); ok {
		d.Name = v
	}
	if v, ok := m["example"]; ok {
		d.Example = v
	}
	return nil
}

// MethodDescriptor is one entry in hello.methods. Bare strings (engine
// builtins, older apps) and maps {name, example_params?, doc?} both
// decode. App-registered commands use the map form so agents discover
// params without reading game source.
type MethodDescriptor struct {
	Name          string `msgpack:"name" json:"name"`
	ExampleParams any    `msgpack:"example_params,omitempty" json:"example_params,omitempty"`
	Doc           string `msgpack:"doc,omitempty" json:"doc,omitempty"`
}

// DecodeMsgpack accepts a string (name-only) or a map with name /
// example_params / doc — same mixed-array pattern as SliceDescriptor.
func (d *MethodDescriptor) DecodeMsgpack(dec *msgpack.Decoder) error {
	code, err := dec.PeekCode()
	if err != nil {
		return err
	}
	if msgpcode.IsString(code) {
		s, err := dec.DecodeString()
		if err != nil {
			return err
		}
		d.Name = s
		return nil
	}
	m, err := dec.DecodeMap()
	if err != nil {
		return err
	}
	if v, ok := m["name"].(string); ok {
		d.Name = v
	}
	if v, ok := m["example_params"]; ok {
		d.ExampleParams = v
	}
	if v, ok := m["doc"].(string); ok {
		d.Doc = v
	}
	return nil
}

// EncodeMsgpack emits a bare string when only Name is set (compact hello
// for engine builtins); otherwise a map so example_params/doc ride the wire.
func (d MethodDescriptor) EncodeMsgpack(enc *msgpack.Encoder) error {
	if d.ExampleParams == nil && d.Doc == "" {
		return enc.EncodeString(d.Name)
	}
	m := map[string]any{"name": d.Name}
	if d.ExampleParams != nil {
		m["example_params"] = d.ExampleParams
	}
	if d.Doc != "" {
		m["doc"] = d.Doc
	}
	return enc.Encode(m)
}

// MethodDescriptors builds name-only descriptors (tests / fake apps).
func MethodDescriptors(names ...string) []MethodDescriptor {
	out := make([]MethodDescriptor, len(names))
	for i, n := range names {
		out[i] = MethodDescriptor{Name: n}
	}
	return out
}

// MethodNames extracts bare names from a hello methods list.
func MethodNames(ms []MethodDescriptor) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		if m.Name != "" {
			out = append(out, m.Name)
		}
	}
	return out
}

// IsEngineMethod reports whether name is in spyder's built-in catalogue
// (as opposed to an app-registered command).
func IsEngineMethod(name string) bool {
	for _, m := range KnownMethods {
		if m == name {
			return true
		}
	}
	return false
}

// Hello is the first message an app sends on a new connection.
type Hello struct {
	AppName    string             `msgpack:"app_name"`
	AppVersion string             `msgpack:"app_version"`
	Methods    []MethodDescriptor `msgpack:"methods"`          // methods the app handles
	Pushes     []string           `msgpack:"pushes,omitempty"` // push categories the app emits
	// Slices enumerates the named state slices the app makes
	// available to `state_query`. Lets agents discover what a game
	// exposes without prior knowledge. Bare strings and {name, example}
	// maps both decode cleanly (see SliceDescriptor).
	Slices []SliceDescriptor `msgpack:"slices,omitempty"`
	// BundleID and Device identify an app that dialled in on its own
	// (dialin.go). A spyder-launched app is already keyed by its launch, so
	// both are optional there.
	BundleID string            `msgpack:"bundle_id,omitempty"`
	Device   map[string]string `msgpack:"device,omitempty"`
	// VersionCode is the installed build's Android versionCode, which a dev
	// build that updates itself reports so its build is visible (🎯T345).
	VersionCode int64 `msgpack:"version_code,omitempty"`
	// LaunchToken is the value spyder passed the app at launch in
	// SPYDER_APP_CHANNEL_TOKEN (LaunchTokenEnv). It proves the sender is
	// the app spyder launched; a listener on a network refuses a wrong one.
	LaunchToken string `msgpack:"launch_token,omitempty"`
	// Nonce asks spyder to prove itself: it signs this in the ack
	// (peerproof.go).
	Nonce string `msgpack:"nonce,omitempty"`
}

// HelloAck is spyder's response.
type HelloAck struct {
	SpyderVersion string `msgpack:"spyder_version"`
	// AcceptedMethods is every non-empty method name from the app's hello
	// (engine builtins and app-registered commands). Spyder forwards any
	// accepted name via Session.Call / app_call; it no longer drops unknown
	// names at handshake.
	AcceptedMethods []string `msgpack:"accepted_methods"`
	// Proof is spyder's signature over the hello's nonce.
	Proof *PeerProof `msgpack:"proof,omitempty"`
}

// Standard method names (apps and spyder share this catalogue).
const (
	MethodHello            = "hello"
	MethodPing             = "ping"
	MethodQuit             = "quit"
	MethodFlush            = "flush"
	MethodBackgrounded     = "backgrounded"
	MethodForegrounded     = "foregrounded"
	MethodLowMemoryWarning = "low_memory_warning"
	MethodPause            = "pause"
	MethodResume           = "resume"
	MethodStep             = "step"
	MethodSpeed            = "speed"
	MethodInputInject      = "input_inject"
	// Sticky per-sensor suppress: one concern per method (not blanket session).
	// suppress stays until unsuppress; set only updates the scripted sample.
	MethodSensorSuppress   = "sensor_suppress"
	MethodSensorSet        = "sensor_set"
	MethodSensorUnsuppress = "sensor_unsuppress"
	MethodSensorStatus     = "sensor_status"
	MethodStateQuery       = "state_query"
	MethodSaveState        = "save_state"
	MethodRestoreState     = "restore_state"
	MethodScreenshotApp    = "screenshot_app"
	MethodAudioSetMuted    = "audio_set_muted"
	MethodAudioStatus      = "audio_status"

	// Tweak control (🎯T91.2): tweak plane on the
	// app-channel so a direct-mode app is tunable via spyder only.
	MethodTweakList  = "tweak_list"
	MethodTweakGet   = "tweak_get"
	MethodTweakSet   = "tweak_set"
	MethodTweakReset = "tweak_reset"

	// 🎯T110 per-instance metrics ring (ge 🎯T166): arm/select/dump frame traces.
	MethodMetricsList   = "metrics_list"
	MethodMetricsArm    = "metrics_arm"
	MethodMetricsDisarm = "metrics_disarm"
	MethodMetricsStatus = "metrics_status"
	MethodMetricsDump   = "metrics_dump"

	// MethodSpawnInstance (🎯T92.1): a game server that advertises this
	// method is a device FACTORY — spyder calls it to fork a new game
	// instance, which dials the given app-channel address back as its own
	// session (an abstract "device"). This is the spawn backend that lets
	// a game server take part in spyder's launcher/pool model.
	MethodSpawnInstance = "spawn_instance"

	// Push (app → spyder) message methods.
	PushLog          = "log"
	PushPerfCounters = "perf"
	// PushProgress is a liveness/progress beat from the app while main-thread
	// work is queued (kit DevSurface). Carries main_queue + ms_since_pump so
	// the host can wait through busy loads and only stall on silence.
	PushProgress = "progress"
)

// KnownMethods is the engine/builtin method catalogue. Used to label
// hello entries as kind=engine vs kind=app in app_methods discovery and
// to document the fixed tool surface. Handshake accepts every method the
// app advertises (including app-private names); KnownMethods is not an
// accept-list anymore.
var KnownMethods = []string{
	MethodPing,
	MethodQuit,
	MethodFlush,
	MethodBackgrounded,
	MethodForegrounded,
	MethodLowMemoryWarning,
	MethodPause,
	MethodResume,
	MethodStep,
	MethodSpeed,
	MethodInputInject,
	MethodSensorSuppress,
	MethodSensorSet,
	MethodSensorUnsuppress,
	MethodSensorStatus,
	MethodStateQuery,
	MethodSaveState,
	MethodRestoreState,
	MethodScreenshotApp,
	MethodAudioSetMuted,
	MethodAudioStatus,
	MethodTweakList,
	MethodTweakGet,
	MethodTweakSet,
	MethodTweakReset,
	MethodMetricsList,
	MethodMetricsArm,
	MethodMetricsDisarm,
	MethodMetricsStatus,
	MethodMetricsDump,
	MethodSpawnInstance,
}
