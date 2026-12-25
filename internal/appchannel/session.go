// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vmihailenco/msgpack/v5"
)

const (
	// DefaultIdleSilence is how long a Call may see *no progress* before
	// timing out. Progress is any session frame that proves the peer is
	// still advancing (response, log/perf push, or a progress beat with a
	// fresh main pump). This is not a wall-clock budget from call start:
	// a 60s cold load that still pumps frames never times out; a wedged
	// main thread with no pump does.
	DefaultIdleSilence = 10 * time.Second

	// HelloTimeout bounds how long spyder waits for the app's first
	// frame to arrive.
	HelloTimeout = 5 * time.Second

	// DefaultLogBufferLines bounds the per-session log push buffer.
	DefaultLogBufferLines = 100_000

	// DefaultPerfBufferSamples bounds the per-session perf push buffer.
	DefaultPerfBufferSamples = 10_000

	// DefaultLogBufferBytes and DefaultPerfBufferBytes bound the same
	// buffers by size: a line cap alone lets 100k large lines pin gigabytes.
	DefaultLogBufferBytes  = 32 << 20
	DefaultPerfBufferBytes = 8 << 20

	// DefaultWriteTimeout bounds every frame write that has no tighter
	// deadline, so a peer that stops reading cannot park a writer forever.
	DefaultWriteTimeout = 10 * time.Second

	// MaxHelloBytes caps the hello frame, which a session keeps for life.
	MaxHelloBytes = 2 << 20
)

// MaxCallDuration is the absolute bound on a Call whose context has no
// deadline. Progress pushes extend the idle budget, never this. A var so
// tests can shorten it.
var MaxCallDuration = 10 * time.Minute

// DefaultRequestTimeout is the idle-silence budget used when Call is
// passed timeout<=0. Kept as an alias so existing call sites that mean
// "use the default" keep compiling; semantics are progress-aware idle,
// not wall-clock from t0.
const DefaultRequestTimeout = DefaultIdleSilence

// KeyedListenerIdleTTL is how long a per-(device, bundle_id) listener
// survives with no live session and no activity before the sweeper
// reaps it. Declared as a var so tests can shorten it.
var KeyedListenerIdleTTL = 24 * time.Hour

// KeyedListenerSweepInterval is how often the manager sweeps keyed
// listeners looking for idle-reap candidates. Declared as a var so
// tests can shorten it.
var KeyedListenerSweepInterval = 5 * time.Minute

// AppKey identifies a (device, bundle_id) pair that the manager
// keeps a singleton listener for. Two launches of the same app on the
// same device share a listener (and port); one app on two devices
// gets two listeners.
type AppKey struct {
	DeviceID string
	BundleID string
}

// LogPush is one structured log entry pushed by the app.
type LogPush struct {
	Timestamp int64  `msgpack:"ts" json:"timestamp"`
	Level     string `msgpack:"level" json:"level"`
	Subsystem string `msgpack:"subsystem,omitempty" json:"subsystem,omitempty"`
	Format    string `msgpack:"format" json:"format"`
	Args      []any  `msgpack:"args,omitempty" json:"args,omitempty"`
	Source    string `msgpack:"-" json:"source"`
}

// PerfPush is one perf-sample batch pushed by the app.
type PerfPush struct {
	Timestamp int64              `msgpack:"ts" json:"timestamp"`
	Samples   map[string]float64 `msgpack:"samples" json:"samples"`
	Source    string             `msgpack:"-" json:"source"`
}

// pending is an in-flight request awaiting a response from the app.
type pending struct {
	id   uint64
	done chan *Envelope
}

// Session is one accepted connection from an app. Owns the read loop,
// the in-flight request table, and the per-session push buffers.
type Session struct {
	ID        string
	Port      int
	Owner     string
	StartedAt time.Time

	listener *Listener // the listener that accepted this session; may be nil in tests

	// DialIn is set when the app opened this session on its own through the
	// dial-in port; Peer names the authenticated sender (tailnet node,
	// lab device or loopback).
	DialIn bool
	Peer   string

	// Proof says how a launch session's sender is known to be the launched
	// app (ProofLoopback, ProofLaunchToken) or that it is not (ProofNone).
	// Set during the hello, before the session is listed.
	Proof string

	// takeMu / taken: whether a lab run has already taken this session over
	// (TakeOnce).
	takeMu sync.Mutex
	taken  bool

	conn   net.Conn
	cancel context.CancelFunc
	done   chan struct{}

	writeGate chan struct{} // serialises writes; initialized under mu

	nextID uint64 // atomic

	mu       sync.Mutex
	hello    *Hello
	ack      *HelloAck
	pending  map[uint64]*pending
	closed   bool
	closeErr error

	// Push buffers (drain on read). logSizes/perfSizes parallel the
	// buffers with each entry's wire size; logBytes/perfBytes are the sums.
	logBuf      []LogPush
	logSizes    []int
	logBytes    int
	logDropped  int
	perfBuf     []PerfPush
	perfSizes   []int
	perfBytes   int
	perfDropped int

	// lastProgress is updated whenever the session sees evidence that
	// the peer is still advancing (see noteProgress). Call waits until
	// a response arrives or lastProgress goes idle for too long.
	lastProgress atomic.Int64 // unix nano

	// onProgress is an optional host hook (dispatch watchdog Beat)
	// copied from Manager at accept time. Invoked from noteProgress.
	onProgress func()

	// onRequest services app → spyder requests (app_requests.go), copied
	// from Manager at accept time; requestSlots bounds how many this session
	// has in flight, globalSlots how many run across all sessions.
	onRequest    RequestHandler
	requestSlots chan struct{}
	globalSlots  chan struct{}

	// peerKey signs the ack (peerproof.go), copied from Manager at accept
	// time.
	peerKey PeerKeySource

	// State captures: per-session table of background pollers that
	// sample state_query{slice} on a fixed interval. Each captureID
	// is unique within a session.
	stateCaptures map[string]*StateCapture

	// commentary is the manager's stream for this session's mic pushes
	// (commentary.go); nil when the session's route does not carry them.
	// micDropped counts refused audio frames since the last mic_state.
	commentary *CommentaryStream
	micDropped atomic.Uint64
	// micSource is the source the app last named in a mic_state ("mic", or
	// "feed" for injected audio); a string.
	micSource atomic.Value
}

// ProgressPush is the app → spyder beat while main-thread work is queued.
type ProgressPush struct {
	Timestamp   int64 `msgpack:"ts" json:"timestamp"`
	MainQueue   int64 `msgpack:"main_queue" json:"main_queue"`
	MsSincePump int64 `msgpack:"ms_since_pump" json:"ms_since_pump"`
}

// Listener returns the listener that accepted this session. Nil for
// sessions created outside the standard accept path (legacy tests).
func (s *Session) Listener() *Listener { return s.listener }

// HelloInfo returns the app's advertised identity + supported methods.
// Returns nil before the handshake completes.
func (s *Session) HelloInfo() *Hello {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hello == nil {
		return nil
	}
	h := *s.hello
	return &h
}

// Supports reports whether the app advertised method m in its Hello.
func (s *Session) Supports(method string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hello == nil {
		return false
	}
	for _, x := range s.hello.Methods {
		if x.Name == method {
			return true
		}
	}
	return false
}

// TakeOnce runs f the first time a run takes this session over, and again
// on later takes only while earlier ones failed; concurrent first takes wait
// for it. A dial-in session is the app's own: the first take is the moment
// spyder makes it fit for a lab (muted, 🎯T345).
func (s *Session) TakeOnce(f func() error) error {
	s.takeMu.Lock()
	defer s.takeMu.Unlock()
	if s.taken {
		return nil
	}
	if err := f(); err != nil {
		return err
	}
	s.taken = true
	return nil
}

// Call sends a request to the app and waits for the response. Returns
// the result bytes (decode with UnpackParams) or an *RPCError.
//
// Wait policy is progress-aware, not "wall clock from t0":
//   - timeout is the maximum *silence* between progress signals (idle).
//     timeout<=0 uses DefaultIdleSilence.
//   - Any session activity resets the idle timer: response frames, log/perf
//     pushes, and kit progress heartbeats (sent while main work is queued).
//   - ctx cancellation is the absolute outer bound (script / tool budgets).
//
// A multi-minute cold load that still produces heartbeats or frames succeeds.
// A dead peer (no traffic at all) fails after the idle budget. Recipes do not
// need settle-sleeps; the framework waits while something is happening.
func (s *Session) Call(ctx context.Context, method string, params any, timeout time.Duration) (msgpack.RawMessage, error) {
	s.mu.Lock()
	if s.closed {
		err := s.closeErr
		s.mu.Unlock()
		return nil, fmt.Errorf("appchannel: session closed: %w", err)
	}
	if err := s.ownerOnlyRefusal(ctx, method); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if s.hello != nil && !s.supportsLocked(method) {
		s.mu.Unlock()
		return nil, &RPCError{Code: ErrCodeUnsupported, Message: fmt.Sprintf("app does not support %q", method)}
	}
	s.mu.Unlock()

	// Progress resets only the idle budget; this is the wall-clock bound
	// for callers that brought none, so a peer trickling pushes cannot hold
	// a tool call open forever.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, MaxCallDuration)
		defer cancel()
	}
	idle := timeout
	if idle <= 0 {
		idle = DefaultIdleSilence
	}
	id := atomic.AddUint64(&s.nextID, 1)
	if id == 0 {
		id = atomic.AddUint64(&s.nextID, 1)
	}
	raw, err := PackParams(params)
	if err != nil {
		return nil, err
	}
	p := &pending{id: id, done: make(chan *Envelope, 1)}

	s.mu.Lock()
	s.pending[id] = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()

	// Count the outbound request as progress so a quiet-but-alive peer
	// that answers just inside idle still works without a prior beat.
	s.noteProgress()

	if err := s.writeEnvelopeContext(ctx, &Envelope{ID: id, Method: method, Params: raw}); err != nil {
		return nil, err
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case env := <-p.done:
			if env.Error != nil {
				return nil, env.Error
			}
			return env.Result, nil
		case <-ctx.Done():
			return nil, &RPCError{Code: ErrCodeTimeout, Message: fmt.Sprintf("timeout calling %s: %v", method, ctx.Err())}
		case <-s.done:
			return nil, &RPCError{Code: ErrCodeNotConnected, Message: "session closed"}
		case <-ticker.C:
			last := s.lastProgress.Load()
			if last == 0 {
				continue
			}
			silent := time.Since(time.Unix(0, last))
			if silent > idle {
				return nil, &RPCError{
					Code: ErrCodeTimeout,
					Message: fmt.Sprintf(
						"timeout calling %s: no progress for %s (idle budget %s)",
						method, silent.Round(time.Millisecond), idle,
					),
				}
			}
		}
	}
}

// LastProgressAt returns when the session last saw peer activity (response,
// push, or progress beat). Before the first activity, StartedAt is returned.
func (s *Session) LastProgressAt() time.Time {
	nanos := s.lastProgress.Load()
	if nanos == 0 {
		return s.StartedAt
	}
	return time.Unix(0, nanos)
}

// noteProgress records that the peer is still advancing.
func (s *Session) noteProgress() {
	s.lastProgress.Store(time.Now().UnixNano())
	if s.onProgress != nil {
		s.onProgress()
	}
}

// Notify sends a push (no id, no response expected).
func (s *Session) Notify(method string, params any) error {
	raw, err := PackParams(params)
	if err != nil {
		return err
	}
	return s.writeEnvelope(&Envelope{Method: method, Params: raw})
}

// DrainLogs returns the buffered log pushes and resets the buffer.
func (s *Session) DrainLogs() ([]LogPush, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.logBuf
	if out == nil {
		out = []LogPush{}
	}
	dropped := s.logDropped
	s.logBuf, s.logSizes, s.logBytes = nil, nil, 0
	s.logDropped = 0
	return out, dropped
}

// DrainPerf returns the buffered perf pushes and resets the buffer.
func (s *Session) DrainPerf() ([]PerfPush, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.perfBuf
	if out == nil {
		out = []PerfPush{}
	}
	dropped := s.perfDropped
	s.perfBuf, s.perfSizes, s.perfBytes = nil, nil, 0
	s.perfDropped = 0
	return out, dropped
}

// Close terminates the session; any in-flight calls receive an error.
// Background state captures are torn down so their goroutines don't
// leak past session end.
//
// Closing s.conn directly is what actually unblocks the readLoop —
// ctx cancellation cannot interrupt a blocking socket read. Without
// this, a peer that vanished without a clean TCP close (the iOS
// app-channel test case that wedged spyder for 4.8h) leaves Close()
// parked on `<-s.done` forever, because readLoop's deferred
// `conn.Close()` (the only path that would unblock the read) cannot
// run until readLoop returns.
func (s *Session) Close() error {
	s.closeStateCaptures()
	s.cancel()
	_ = s.conn.Close()
	<-s.done
	return nil
}

// supportsLocked: caller holds s.mu.
func (s *Session) supportsLocked(method string) bool {
	if s.hello == nil {
		return true // pre-handshake, allow (hello itself)
	}
	for _, x := range s.hello.Methods {
		if x.Name == method {
			return true
		}
	}
	return false
}

func (s *Session) writeEnvelope(env *Envelope) error {
	return s.writeEnvelopeContext(context.Background(), env)
}

// Context bounds both waiting behind another writer and the actual TCP write.
// A timed-out frame must never sit queued and apply a stale development lease.
func (s *Session) writeEnvelopeContext(ctx context.Context, env *Envelope) error {
	// Every write is bounded: a caller without a deadline gets
	// DefaultWriteTimeout, so a peer that stops reading never parks a
	// writer (or the read loop answering it) forever.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultWriteTimeout)
		defer cancel()
	}
	body, err := encodeFrameBody(env)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.writeGate == nil {
		s.writeGate = make(chan struct{}, 1)
	}
	gate := s.writeGate
	s.mu.Unlock()
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-gate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := s.conn.SetWriteDeadline(deadline); err != nil {
			return err
		}
	}
	if ctx.Done() != nil {
		aborted := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { _ = s.conn.SetWriteDeadline(time.Now()); close(aborted) })
		defer func() {
			if !stop() {
				<-aborted
			}
			// The next writer owns a new deadline; a closed connection is already
			// unusable, so failure to clear its deadline needs no further recovery.
			_ = s.conn.SetWriteDeadline(time.Time{})
		}()
	}
	if err := writeFrameBody(s.conn, body); err != nil {
		// A partial frame corrupts framing. Closing wakes all pending calls and
		// prevents later requests from completing that timed-out frame.
		_ = s.conn.Close()
		return err
	}
	return nil
}

// readLoop pumps frames from conn, routing requests/responses/pushes
// to the appropriate handler. Closes the session on read error.
func (s *Session) readLoop(ctx context.Context) {
	defer close(s.done)
	defer s.conn.Close()
	// The session lives no longer than its context: a stopped listener or
	// a closed dial-in front end ends it even while the app is silent.
	defer context.AfterFunc(ctx, func() { _ = s.conn.Close() })()

	for {
		env, err := ReadFrame(s.conn)
		if err != nil {
			s.mu.Lock()
			s.closed = true
			s.closeErr = err
			// Drain pending: wake every in-flight Caller with a sentinel.
			for _, p := range s.pending {
				select {
				case p.done <- &Envelope{Error: &RPCError{Code: ErrCodeNotConnected, Message: "session closed: " + err.Error()}}:
				default:
				}
			}
			s.mu.Unlock()
			s.commentaryClosed()
			if !errors.Is(err, net.ErrClosed) {
				slog.Info("appchannel: read loop ended",
					"session_id", s.ID, "remote", s.conn.RemoteAddr().String(), "error", err)
			}
			return
		}
		s.handleFrame(env)
	}
}

func (s *Session) handleFrame(env *Envelope) {
	switch {
	case env.IsResponse():
		s.noteProgress()
		s.mu.Lock()
		p := s.pending[env.ID]
		s.mu.Unlock()
		if p == nil {
			slog.Warn("appchannel: response for unknown id",
				"session_id", s.ID, "id", env.ID)
			return
		}
		// done holds one response; a duplicate id must not block the read loop.
		select {
		case p.done <- env:
		default:
			slog.Warn("appchannel: duplicate response id", "session_id", s.ID, "id", env.ID)
		}
	case env.IsPush():
		s.handlePush(env)
	case env.IsRequest():
		s.handleAppRequest(env)
	}
}

func (s *Session) handlePush(env *Envelope) {
	switch env.Method {
	case PushLog:
		s.noteProgress()
		var lp LogPush
		if err := UnpackParams(env.Params, &lp); err != nil {
			slog.Debug("appchannel: bad log push", "error", err)
			return
		}
		lp.Source = s.conn.RemoteAddr().String()
		size := len(env.Params)
		s.mu.Lock()
		for len(s.logBuf) > 0 && (len(s.logBuf) >= DefaultLogBufferLines || s.logBytes+size > DefaultLogBufferBytes) {
			s.logBytes -= s.logSizes[0]
			s.logBuf, s.logSizes = s.logBuf[1:], s.logSizes[1:]
			s.logDropped++
		}
		if size > DefaultLogBufferBytes {
			s.logDropped++
		} else {
			s.logBuf, s.logSizes = append(s.logBuf, lp), append(s.logSizes, size)
			s.logBytes += size
		}
		s.mu.Unlock()
	case PushPerfCounters:
		s.noteProgress()
		var pp PerfPush
		if err := UnpackParams(env.Params, &pp); err != nil {
			slog.Debug("appchannel: bad perf push", "error", err)
			return
		}
		pp.Source = s.conn.RemoteAddr().String()
		size := len(env.Params)
		s.mu.Lock()
		for len(s.perfBuf) > 0 && (len(s.perfBuf) >= DefaultPerfBufferSamples || s.perfBytes+size > DefaultPerfBufferBytes) {
			s.perfBytes -= s.perfSizes[0]
			s.perfBuf, s.perfSizes = s.perfBuf[1:], s.perfSizes[1:]
			s.perfDropped++
		}
		if size > DefaultPerfBufferBytes {
			s.perfDropped++
		} else {
			s.perfBuf, s.perfSizes = append(s.perfBuf, pp), append(s.perfSizes, size)
			s.perfBytes += size
		}
		s.mu.Unlock()
	case PushProgress:
		// Channel-thread heartbeats while main work is queued. Counts as
		// progress for Call's idle timer (something is still happening on
		// the peer). Payload (main_queue, ms_since_pump) is diagnostic;
		// absolute outer bounds stay on ctx / script max_duration.
		var pp ProgressPush
		if err := UnpackParams(env.Params, &pp); err != nil {
			slog.Debug("appchannel: bad progress push", "error", err)
			return
		}
		_ = pp
		s.noteProgress()
	default:
		if s.handleCommentaryPush(env) {
			return
		}
		slog.Debug("appchannel: unknown push", "method", env.Method)
	}
}

// handshake reads the first frame from the app, expects it to be a
// `hello` request, records the Hello, sends back a HelloAck. Run from
// the read loop before handing off to normal frame routing — but
// implemented as a one-shot ReadFrame here so the dispatcher logic
// stays simple.
func (s *Session) handshake() error { return s.handshakeChecked(nil) }

// handshakeChecked is handshake with a gate on the hello: check runs before
// any HelloAck is sent, so a refused app never sees the channel go live.
func (s *Session) handshakeChecked(check func(*Hello) error) error {
	if err := s.conn.SetReadDeadline(time.Now().Add(HelloTimeout)); err != nil {
		return err
	}
	env, err := ReadFrameLimit(s.conn, MaxHelloBytes)
	if err != nil {
		return fmt.Errorf("appchannel: hello read: %w", err)
	}
	_ = s.conn.SetReadDeadline(time.Time{}) // clear deadline

	if env.Method != MethodHello || env.ID == 0 {
		_ = s.writeEnvelope(&Envelope{
			ID:    env.ID,
			Error: &RPCError{Code: ErrCodeInvalidRequest, Message: "first message must be hello"},
		})
		return fmt.Errorf("appchannel: expected hello, got method=%q id=%d", env.Method, env.ID)
	}
	var hello Hello
	if err := UnpackParams(env.Params, &hello); err != nil {
		_ = s.writeEnvelope(&Envelope{
			ID:    env.ID,
			Error: &RPCError{Code: ErrCodeInvalidParams, Message: "malformed hello: " + err.Error()},
		})
		return fmt.Errorf("appchannel: bad hello: %w", err)
	}
	if check != nil {
		if err := check(&hello); err != nil {
			_ = s.writeEnvelope(&Envelope{
				ID:    env.ID,
				Error: &RPCError{Code: ErrCodeInvalidParams, Message: "hello refused: " + err.Error()},
			})
			return fmt.Errorf("appchannel: hello refused: %w", err)
		}
	}

	// Accept every method the app advertised (engine + app-registered).
	// Agents discover the surface via app_methods and invoke via app_call
	// (or the fixed app_* tools for known engine methods).
	accepted := MethodNames(hello.Methods)
	ack := &HelloAck{SpyderVersion: spyderVersion, AcceptedMethods: accepted, Proof: s.proof(&hello)}

	s.mu.Lock()
	s.hello = &hello
	s.ack = ack
	s.mu.Unlock()

	ackRaw, _ := PackParams(ack)
	if err := s.writeEnvelope(&Envelope{ID: env.ID, Result: ackRaw}); err != nil {
		return fmt.Errorf("appchannel: hello ack write: %w", err)
	}

	slog.Info("appchannel: handshake complete",
		"session_id", s.ID, "remote", s.conn.RemoteAddr().String(),
		"app_name", hello.AppName, "app_version", hello.AppVersion,
		"app_methods", len(hello.Methods))
	return nil
}

// spyderVersion is set by the daemon at startup via SetSpyderVersion.
// Default "dev" matches the in-source placeholder so unit tests run.
var spyderVersion = "dev"

// SetSpyderVersion sets the version string returned in HelloAck. Call
// once at daemon startup.
func SetSpyderVersion(v string) { spyderVersion = v }

// maxEndedSessions bounds the stale-session diagnosis memory (🎯T119).
const maxEndedSessions = 256

// Manager owns the per-session table and the listener that produces
// new sessions. One per daemon.
type Manager struct {
	onSession func(string, *Session)
	mu        sync.Mutex
	sessions  map[string]*Session
	keyed     map[AppKey]*Listener

	// ended remembers the AppKey each recently ended session was
	// accepted under, so a stale session_id can be diagnosed with the
	// (device, bundle_id) it belonged to (🎯T119). endedOrder is the
	// FIFO eviction queue.
	ended      map[string]AppKey
	endedOrder []string

	closeFn func()

	// onProgress is copied onto each accepted Session (🎯T103.1).
	onProgress func()

	// onRequest is copied onto each accepted Session (🎯T345); appSlots is
	// shared by them all (maxAppRequestsTotal).
	onRequest RequestHandler
	appSlots  chan struct{}

	// peerKey is copied onto each accepted Session (peerproof.go).
	peerKey PeerKeySource

	// commentary is every session's microphone pushes (commentary.go).
	commentary *CommentaryStream

	// dialInWatches each collect the peer of every dial-in session that
	// goes live while they are open (WatchDialIn).
	dialInWatches map[*DialInWatch]struct{}
}

// DialInWatch records which dial-in peers were live at any moment of a
// window: the ones live when it opened, every one that went live while it
// was open, and the ones live when it closed. A tool call that may carry an
// app's words decides their provenance over its whole run this way, so a
// peer that comes and goes mid-call is still named.
type DialInWatch struct {
	m     *Manager
	peers map[string]struct{}
}

// WatchDialIn opens a DialInWatch.
func (m *Manager) WatchDialIn() *DialInWatch {
	w := &DialInWatch{m: m, peers: map[string]struct{}{}}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dialInWatches == nil {
		m.dialInWatches = map[*DialInWatch]struct{}{}
	}
	m.dialInWatches[w] = struct{}{}
	w.addLiveLocked()
	return w
}

func (w *DialInWatch) addLiveLocked() {
	for _, s := range w.m.sessions {
		if s.DialIn {
			w.peers[s.Peer] = struct{}{}
		}
	}
}

// Done closes the watch and returns the peers it saw, sorted.
func (w *DialInWatch) Done() []string {
	w.m.mu.Lock()
	delete(w.m.dialInWatches, w)
	w.addLiveLocked()
	w.m.mu.Unlock()
	out := make([]string, 0, len(w.peers))
	for p := range w.peers {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// noteLiveLocked tells the open watches a session went live. Caller holds
// m.mu.
func (m *Manager) noteLiveLocked(s *Session) {
	if !s.DialIn {
		return
	}
	for w := range m.dialInWatches {
		w.peers[s.Peer] = struct{}{}
	}
}

// NewManager returns a Manager with the GC sweeper running.
func NewManager() *Manager {
	m := &Manager{
		sessions: map[string]*Session{},
		keyed:    map[AppKey]*Listener{},
		ended:    map[string]AppKey{},
		appSlots: make(chan struct{}, maxAppRequestsTotal),

		commentary: newCommentaryStream(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.closeFn = cancel
	go m.sweep(ctx)
	return m
}

// SetOnProgress installs a hook invoked from Session.noteProgress on
// every accepted session created after this call. Used by spyder's
// dispatch watchdog so an in-flight app_call with peer heartbeats is
// not mistaken for a wedged handler (🎯T103.1).
func (m *Manager) SetOnProgress(fn func()) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onProgress = fn
	m.mu.Unlock()
}

func (m *Manager) progressHook() func() {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.onProgress
}

// SetOnSession installs a lifecycle observer before serving. The callback runs
// after hello acceptance / session removal, outside the manager lock.
func (m *Manager) SetOnSession(fn func(string, *Session)) {
	m.mu.Lock()
	m.onSession = fn
	m.mu.Unlock()
}

func (m *Manager) sessionEvent(kind string, s *Session) {
	m.mu.Lock()
	fn := m.onSession
	m.mu.Unlock()
	if fn != nil {
		fn(kind, s)
	}
}

// StartParams configures a new listener.
type StartParams struct {
	Owner string
	Key   AppKey // when non-zero, the listener is registered under this key
	LAN   bool   // expose to LAN only for peers without a loopback transport
	// Bind is the one address a LAN listener binds: the address the app is
	// told to dial. Empty with LAN binds every interface, which only tests
	// use; a launch always names the address (AcquireListenerOn).
	Bind string
}

// LaunchTokenEnv carries a listener's launch token to the app spyder
// launches, beside SPYDER_APP_CHANNEL. The app returns it in its hello
// (Hello.LaunchToken) to prove it is the app spyder launched and not
// another host that found the port.
const LaunchTokenEnv = "SPYDER_APP_CHANNEL_TOKEN"

// RequireLaunchTokenEnv set to 1 makes a LAN listener refuse a hello
// without the launch token. It is off by default because apps built
// before the token existed do not send it; a wrong token is always
// refused.
const RequireLaunchTokenEnv = "SPYDER_APP_CHANNEL_REQUIRE_TOKEN"

// maxLaunchPending caps one listener's connections between accept and the
// end of the hello. A launch listener expects one app; excess connections
// are closed at once so a peer cannot hold sockets and goroutines open.
const maxLaunchPending = 8

// Listener is the sentinel returned by GetOrCreateListener; the
// underlying TCP listener stays open until Stop is called or the
// sweeper reaps it. Each accepted connection becomes a Session.
type Listener struct {
	ID    string
	Port  int
	Owner string
	Key   AppKey // zero value when this listener is not keyed (legacy/test path)

	mgr      *Manager
	listener net.Listener
	cancel   context.CancelFunc
	done     chan struct{}

	mu                sync.Mutex
	sessions          []*Session // sessions accepted on this listener
	lastTouched       time.Time
	injectedAddress   string // last SPYDER_APP_CHANNEL passed to a launch for this key
	accepted          int64  // established TCP connections returned by Accept (not raw SYNs)
	handshakeFailures int64
	lastRemote        string
	lastAttempt       time.Time
	cleanup           func() // transport mapping, run once on Stop
	stopOnce          sync.Once
	stopped           bool
	// joining counts dial-in sessions handed this listener by
	// dialInListener that serve has not yet taken or refused; an idle
	// listener with one joining is not idle (stopIfIdle).
	joining int
	lan     bool
	// bind is the address a LAN listener is bound to ("" = every
	// interface, tests only); token is its launch token; pendingHello
	// bounds connections that have not finished their hello. All fixed at
	// creation.
	bind         string
	token        string
	pendingHello chan struct{}
	// dialIn marks a socketless listener that keys sessions an app opened on
	// its own through the dial-in port (dialin.go). Its key's device id is
	// the authenticated peer (IsDialInDevice), never a launched device.
	// ID, Port, Key, listener, cancel, lan and dialIn are fixed at creation.
	dialIn bool
}

// GetOrCreateListener returns the keyed listener for `key`, creating
// one (and binding a kernel-assigned TCP port) on first call. The
// listener survives app crashes/relaunches — a new connection on the
// same port becomes a fresh Session under the same listener_id and
// port. The listener is reaped by the sweeper after
// `KeyedListenerIdleTTL` with no live session and no Touch.
func (m *Manager) GetOrCreateListener(key AppKey) (*Listener, error) {
	return m.GetOrCreateListenerAt(key, false)
}

// GetOrCreateListenerAt binds to LAN only for peers whose app cannot reach
// host loopback. A key cannot silently change exposure while active.
func (m *Manager) GetOrCreateListenerAt(key AppKey, lan bool) (*Listener, error) {
	l, _, err := m.AcquireListener(key, lan)
	return l, err
}

// AcquireListener reports creation atomically so a failed launch only
// unwinds a mapping it created, never an existing app's shared channel.
func (m *Manager) AcquireListener(key AppKey, lan bool) (*Listener, bool, error) {
	return m.acquireListener(key, lan, "")
}

// AcquireListenerOn is AcquireListener for a launch: bind is the address
// the app will be told to dial. A loopback address (or the emulator's host
// alias, which arrives on loopback) gives a loopback listener. Any other
// address gives a listener bound to that address alone, so a physical
// device's listener is reachable on the one network chosen for it and not
// on every network the Mac is attached to.
func (m *Manager) AcquireListenerOn(key AppKey, bind string) (*Listener, bool, error) {
	if ip := net.ParseIP(bind); bind == "" || bind == "10.0.2.2" || (ip != nil && ip.IsLoopback()) {
		return m.acquireListener(key, false, "")
	}
	return m.acquireListener(key, true, bind)
}

func (m *Manager) acquireListener(key AppKey, lan bool, bind string) (*Listener, bool, error) {
	if key.DeviceID == "" || key.BundleID == "" {
		return nil, false, fmt.Errorf("appchannel: GetOrCreateListener: key.DeviceID and key.BundleID are required")
	}
	if IsDialInDevice(key.DeviceID) {
		return nil, false, fmt.Errorf("appchannel: device %q names a dial-in peer; spyder cannot launch onto it", key.DeviceID)
	}
	// reuse decides what to do with the listener the key already has.
	reuse := func(l *Listener) (*Listener, bool, error) {
		if l.dialIn {
			// Unreachable while dial-in device ids keep their own namespace;
			// a launch must never join or displace an app's own connection.
			return nil, false, fmt.Errorf("appchannel: %v is held by a dial-in session", key)
		}
		if l.lan != lan {
			return nil, false, fmt.Errorf("appchannel: listener %v already uses LAN=%t", key, l.lan)
		}
		l.Touch()
		return l, false, nil
	}
	m.mu.Lock()
	if l, ok := m.keyed[key]; ok {
		m.mu.Unlock()
		// The Mac's address on the device's network changed (a replugged
		// cable, another Wi-Fi) and the old one is gone: the listener bound
		// to it can never be reached again. Replace it. While the old
		// address is still up the listener stays, and the caller injects
		// its address (BindHost).
		if lan && l.lan && !l.dialIn && bind != "" && l.bind != "" && l.bind != bind && !LocalAddress(l.bind) {
			slog.Info("appchannel: listener's address is gone; replacing it",
				"listener_id", l.ID, "old", l.bind, "new", bind)
			l.Stop()
		} else {
			return reuse(l)
		}
	} else {
		m.mu.Unlock()
	}

	l, err := m.startListener(StartParams{Key: key, LAN: lan, Bind: bind})
	if err != nil {
		return nil, false, err
	}
	// Race-resolve: another caller may have created concurrently.
	m.mu.Lock()
	if existing, ok := m.keyed[key]; ok {
		m.mu.Unlock()
		// We lost the race; tear down the duplicate.
		l.Stop()
		return reuse(existing)
	}
	m.keyed[key] = l
	m.mu.Unlock()
	l.Touch()
	return l, true, nil
}

// LocalAddress reports whether host is an address of one of this
// machine's interfaces now.
func LocalAddress(host string) bool {
	want := net.ParseIP(host)
	if want == nil {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true // cannot tell: keep what works
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.Equal(want) {
			return true
		}
	}
	return false
}

// BindHost is the address a LAN listener is bound to, "" for a loopback
// listener (and for a test listener bound to every interface).
func (l *Listener) BindHost() string { return l.bind }

// LaunchToken is the value the launched app returns in its hello.
func (l *Listener) LaunchToken() string { return l.token }

// LookupKeyed returns the keyed listener for `key` if one exists.
func (m *Manager) LookupKeyed(key AppKey) (*Listener, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.keyed[key]
	return l, ok
}

// KeyedListeners returns a snapshot of all keyed listeners.
func (m *Manager) KeyedListeners() []*Listener {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Listener, 0, len(m.keyed))
	for _, l := range m.keyed {
		out = append(out, l)
	}
	return out
}

// Start opens an unkeyed listener (the legacy/test path). Production
// callers should use GetOrCreateListener so the listener is tracked
// in the per-(device, bundle_id) registry.
func (m *Manager) Start(p StartParams) (*Listener, error) {
	return m.startListener(p)
}

// startListener binds a port and starts the accept loop. Internal —
// public callers go through GetOrCreateListener or Start.
func (m *Manager) startListener(p StartParams) (*Listener, error) {
	host := "127.0.0.1:0"
	if p.LAN {
		host = "0.0.0.0:0"
		if p.Bind != "" {
			ip := net.ParseIP(p.Bind)
			if ip == nil || ip.To4() == nil || ip.IsUnspecified() {
				return nil, fmt.Errorf("appchannel: listen: %q is not one IPv4 address to bind", p.Bind)
			}
			host = net.JoinHostPort(ip.To4().String(), "0")
		}
	}
	ln, err := net.Listen("tcp4", host)
	if err != nil {
		return nil, fmt.Errorf("appchannel: listen on %s: %w", host, err)
	}
	token, err := newLaunchToken()
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	id, err := newID()
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &Listener{
		ID:           id,
		Port:         ln.Addr().(*net.TCPAddr).Port,
		Owner:        p.Owner,
		Key:          p.Key,
		mgr:          m,
		listener:     ln,
		cancel:       cancel,
		done:         make(chan struct{}),
		lastTouched:  time.Now(),
		lan:          p.LAN,
		bind:         p.Bind,
		token:        token,
		pendingHello: make(chan struct{}, maxLaunchPending),
	}
	go l.acceptLoop(ctx)
	slog.Info("appchannel: listener started",
		"listener_id", id, "addr", ln.Addr().String(), "owner", p.Owner,
		"device_id", p.Key.DeviceID, "bundle_id", p.Key.BundleID)
	return l, nil
}

// RecordInjectedAddress tracks the actual launch value, including explicit overrides.
func (l *Listener) RecordInjectedAddress(addr string) {
	l.mu.Lock()
	l.injectedAddress = addr
	l.mu.Unlock()
}

// Connectivity is a race-safe snapshot of the listener's observable transport state.
// Accept only sees established connections; a firewall-dropped SYN is invisible here.
type Connectivity struct {
	ListenAddress     string `json:"listen_address"`
	BindFamily        string `json:"bind_family"`
	InjectedAddress   string `json:"injected_address,omitempty"`
	Accepted          int64  `json:"accepted_tcp"`
	HandshakeFailures int64  `json:"handshake_failures"`
	LastRemote        string `json:"last_remote,omitempty"`
	LastAttempt       string `json:"last_attempt,omitempty"`
}

func (l *Listener) Connectivity() Connectivity {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listener == nil {
		c := Connectivity{ListenAddress: "dial-in", BindFamily: "dial-in", Accepted: l.accepted,
			HandshakeFailures: l.handshakeFailures, LastRemote: l.lastRemote}
		if !l.lastAttempt.IsZero() {
			c.LastAttempt = l.lastAttempt.Format(time.RFC3339Nano)
		}
		return c
	}
	addr := l.listener.Addr().String()
	family := "unknown"
	if tcp, ok := l.listener.Addr().(*net.TCPAddr); ok {
		if tcp.IP.To4() != nil {
			family = "v4"
		} else if tcp.IP.To16() != nil {
			family = "v6"
			if ln, ok := l.listener.(*net.TCPListener); ok {
				if raw, err := ln.SyscallConn(); err == nil {
					_ = raw.Control(func(fd uintptr) {
						if only, err := syscall.GetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY); err == nil && only == 0 {
							family = "dual"
						}
					})
				}
			}
		}
	}
	c := Connectivity{ListenAddress: addr, BindFamily: family, InjectedAddress: l.injectedAddress,
		Accepted: l.accepted, HandshakeFailures: l.handshakeFailures, LastRemote: l.lastRemote}
	if !l.lastAttempt.IsZero() {
		c.LastAttempt = l.lastAttempt.Format(time.RFC3339Nano)
	}
	return c
}

// Touch updates the listener's last-activity timestamp; the idle reaper
// uses this to decide whether a listener with zero live sessions has
// been quiet long enough to drop.
func (l *Listener) Touch() {
	l.mu.Lock()
	l.lastTouched = time.Now()
	l.mu.Unlock()
}

// LastTouched returns the listener's last-activity timestamp.
func (l *Listener) LastTouched() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastTouched
}

// Stop closes the listener and all sessions accepted on it. If the
// listener was keyed, it is also removed from the manager's keyed
// registry.
func (l *Listener) Stop() {
	l.stopOnce.Do(l.stop)
}

// SetCleanup registers a transport teardown before the injected address is
// given to the app. The callback runs after the listener is closed.
func (l *Listener) SetCleanup(fn func()) {
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		fn()
		return
	}
	l.cleanup = fn
	l.mu.Unlock()
}

func (l *Listener) stop() {
	l.cancel()
	// stopped is set first: serve refuses a session that arrives after this
	// point, so none can register on a listener that is going away.
	l.mu.Lock()
	l.stopped = true
	l.mu.Unlock()
	if l.listener != nil {
		_ = l.listener.Close()
		<-l.done
	}
	l.mu.Lock()
	cleanup := l.cleanup
	l.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}

	l.mu.Lock()
	sessions := append([]*Session(nil), l.sessions...)
	l.mu.Unlock()
	for _, s := range sessions {
		_ = s.Close()
	}

	l.mgr.mu.Lock()
	for _, s := range sessions {
		delete(l.mgr.sessions, s.ID)
		l.mgr.noteEndedLocked(s.ID, l.Key)
	}
	if l.Key != (AppKey{}) {
		if existing, ok := l.mgr.keyed[l.Key]; ok && existing == l {
			delete(l.mgr.keyed, l.Key)
		}
	}
	l.mgr.mu.Unlock()
}

// Sessions returns a snapshot of accepted sessions on this listener.
func (l *Listener) Sessions() []*Session {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*Session, len(l.sessions))
	copy(out, l.sessions)
	return out
}

func (l *Listener) acceptLoop(ctx context.Context) {
	defer close(l.done)
	for {
		conn, err := l.listener.Accept()
		if err != nil {
			if ctx.Err() == nil {
				slog.Info("appchannel: accept error", "listener_id", l.ID, "error", err)
			}
			return
		}
		l.mu.Lock()
		l.accepted++
		l.lastAttempt = time.Now()
		l.lastRemote = conn.RemoteAddr().String()
		l.mu.Unlock()
		// Bound the connections that have not said hello yet.
		select {
		case l.pendingHello <- struct{}{}:
		default:
			l.mu.Lock()
			l.handshakeFailures++
			l.mu.Unlock()
			slog.Warn("appchannel: too many connections waiting to say hello; closing one",
				"listener_id", l.ID, "remote", conn.RemoteAddr().String(), "limit", maxLaunchPending)
			_ = conn.Close()
			continue
		}
		go l.handleConn(ctx, conn)
	}
}

func (l *Listener) handleConn(ctx context.Context, conn net.Conn) {
	// The slot is held until the hello is over, whichever way it ends.
	releaseHello := sync.OnceFunc(func() { <-l.pendingHello })
	defer releaseHello()
	id, err := newID()
	if err != nil {
		_ = conn.Close()
		return
	}
	sCtx, sCancel := context.WithCancel(ctx)
	s := &Session{
		ID:            id,
		Port:          l.Port,
		Owner:         l.Owner,
		StartedAt:     time.Now(),
		listener:      l,
		conn:          conn,
		cancel:        sCancel,
		done:          make(chan struct{}),
		pending:       map[uint64]*pending{},
		stateCaptures: map[string]*StateCapture{},
		onProgress:    l.mgr.progressHook(),
		peerKey:       l.mgr.peerKeyHook(),
		// No onRequest: a launch session never services app requests
		// (servesAppRequests); its refusals still go through the slots.
		requestSlots: make(chan struct{}, maxAppRequests),
	}
	// Microphone audio becomes words in an agent's thread, so it is taken
	// only from a peer this Mac can vouch for: a loopback listener (a
	// simulator, a desktop build, or a USB device through adb reverse). A
	// LAN listener takes any caller that reaches its port.
	if !l.lan {
		s.commentary = l.mgr.commentary
	}

	if err := s.handshakeChecked(l.checkLaunchToken(s)); err != nil {
		l.mu.Lock()
		l.handshakeFailures++
		l.mu.Unlock()
		slog.Warn("appchannel: handshake failed",
			"session_id", id, "remote", conn.RemoteAddr().String(), "error", err)
		_ = conn.Close()
		return
	}
	releaseHello()

	l.serve(sCtx, s)
}

// Proofs a launch session can carry of who is on the other end.
const (
	// ProofLoopback: the listener is on loopback, reachable by a process on
	// this Mac, a simulator, or a USB device through adb reverse.
	ProofLoopback = "loopback"
	// ProofLaunchToken: the hello carried this listener's launch token,
	// which only the app spyder launched was given.
	ProofLaunchToken = "launch_token"
	// ProofNone: a LAN listener took a hello without the token. Any host
	// that can reach the address could be the one answering.
	ProofNone = "none"
)

// checkLaunchToken is the hello gate for a launch listener. A token that
// is present must be this listener's. A LAN listener's hello without one
// is refused when RequireLaunchTokenEnv is set, and otherwise accepted and
// marked unproven (apps built before the token do not send it).
func (l *Listener) checkLaunchToken(s *Session) func(*Hello) error {
	return func(h *Hello) error {
		switch {
		case h.LaunchToken != "":
			if subtle.ConstantTimeCompare([]byte(h.LaunchToken), []byte(l.token)) != 1 {
				return errors.New("launch_token does not match this launch")
			}
			s.Proof = ProofLaunchToken
		case !l.lan:
			s.Proof = ProofLoopback
		case os.Getenv(RequireLaunchTokenEnv) == "1":
			return fmt.Errorf("this listener needs the launch token (%s) in the hello's launch_token", LaunchTokenEnv)
		default:
			s.Proof = ProofNone
			slog.Warn("appchannel: an app joined a network listener without the launch token; any host that reaches the address could be answering. Update the app's engine to send launch_token, then set "+RequireLaunchTokenEnv+"=1",
				"listener_id", l.ID, "bind", l.listener.Addr().String(), "remote", s.conn.RemoteAddr().String(),
				"device_id", l.Key.DeviceID, "bundle_id", l.Key.BundleID)
		}
		return nil
	}
}

// newLaunchToken is 16 random bytes as hex.
func newLaunchToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("appchannel: launch token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// noteEndedLocked records that session id (accepted under key) has
// ended, evicting the oldest record past maxEndedSessions. Caller
// holds m.mu.
func (m *Manager) noteEndedLocked(id string, key AppKey) {
	if _, dup := m.ended[id]; dup {
		return
	}
	m.ended[id] = key
	m.endedOrder = append(m.endedOrder, id)
	if len(m.endedOrder) > maxEndedSessions {
		delete(m.ended, m.endedOrder[0])
		m.endedOrder = m.endedOrder[1:]
	}
}

// EndedSessionKey reports the (device, bundle_id) key a now-ended
// session was accepted under, when the session ended recently enough
// to still be remembered (🎯T119 stale-sid diagnosis).
func (m *Manager) EndedSessionKey(id string) (AppKey, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.ended[id]
	return key, ok
}

// GetSession returns the session by ID, if any.
func (m *Manager) GetSession(id string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	return s, ok
}

// Sessions returns a snapshot of every live session across all listeners.
func (m *Manager) Sessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	return out
}

// Close shuts down the sweeper. Listeners must be stopped individually.
func (m *Manager) Close() {
	m.closeFn()
}

func (m *Manager) sweep(ctx context.Context) {
	t := time.NewTicker(KeyedListenerSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.ReapIdleKeyedListeners()
		}
	}
}

// ReapIdleKeyedListeners stops and removes any keyed listener that
// has no live session and whose lastTouched is older than
// KeyedListenerIdleTTL. Called by the background sweeper; exported
// so tests (and operational tooling) can force a synchronous pass.
func (m *Manager) ReapIdleKeyedListeners() {
	m.mu.Lock()
	candidates := make([]*Listener, 0, len(m.keyed))
	for _, l := range m.keyed {
		candidates = append(candidates, l)
	}
	m.mu.Unlock()

	cutoff := time.Now().Add(-KeyedListenerIdleTTL)
	for _, l := range candidates {
		l.mu.Lock()
		live := len(l.sessions)
		last := l.lastTouched
		l.mu.Unlock()
		if live > 0 {
			continue
		}
		if last.After(cutoff) {
			continue
		}
		slog.Info("appchannel: reaping idle keyed listener",
			"listener_id", l.ID, "port", l.Port,
			"device_id", l.Key.DeviceID, "bundle_id", l.Key.BundleID,
			"idle_for", time.Since(last).Round(time.Second).String())
		l.Stop()
	}
}

func newID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
