// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// DefaultDialInPort is the standard port a development build dials when its
// build baked in spyder's address. The connection carries the same frames,
// hello and RPCs as a spyder-launched app channel; only who opens it differs.
const DefaultDialInPort = 3033

// Dial-in device ids. A dial-in session is keyed by who the network says
// the peer is, never by anything the app claims in its hello, and these
// ids cannot name a device spyder launches onto: a dial-in session never
// joins, displaces or stands in for a launched one, and never satisfies a
// check that a device is physically attached.
const (
	// DialInTailnetPrefix + MagicDNS name: an owner node proved by
	// tailscale whois.
	DialInTailnetPrefix = "tailnet:"
	// DialInLoopback: a process on this Mac (a simulator, or a USB device
	// through adb reverse). Loopback proves nothing about which device.
	DialInLoopback = "loopback"
	// DialInLANPrefix + IP: an address the owner listed in
	// SPYDER_DIAL_IN_ALLOW.
	DialInLANPrefix = "lan:"
)

// IsDialInDevice reports whether a device id names a dial-in peer.
func IsDialInDevice(id string) bool {
	return id == DialInLoopback || strings.HasPrefix(id, DialInTailnetPrefix) || strings.HasPrefix(id, DialInLANPrefix)
}

// Dial-in resource bounds. Admission runs before a single byte is read;
// these bound what an admitted or would-be peer can hold.
const (
	// maxDialInPending caps connections between accept and the end of the
	// handshake (identity lookup + hello). Excess connections are closed
	// at once.
	maxDialInPending = 32
	// maxDialInSessions caps live dial-in sessions.
	maxDialInSessions = 64
	// dialInAuthorizeTimeout bounds the identity lookup.
	dialInAuthorizeTimeout = 5 * time.Second
)

// bundleIDPattern is what a dial-in hello may name as its bundle id: it
// becomes part of a session key, a log field and tool output.
var bundleIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)

// DialInConfig decides who may dial in.
type DialInConfig struct {
	// Authorize runs on the accepted connection before a single byte is
	// read. It returns the peer's dial-in device id (IsDialInDevice), which
	// keys the session, or an error to drop the connection.
	Authorize func(ctx context.Context, conn net.Conn) (deviceID string, err error)
}

// DialIn is the running set of dial-in sockets.
type DialIn struct {
	mgr *Manager
	cfg DialInConfig

	ctx    context.Context
	cancel context.CancelFunc

	pending chan struct{} // pre-handshake slots

	reconcileMu sync.Mutex // one Reconcile at a time

	mu      sync.Mutex
	sockets map[string]net.Listener
	live    int
	closed  bool
}

// NewDialIn returns a dial-in front end with no sockets; Reconcile binds.
func (m *Manager) NewDialIn(cfg DialInConfig) (*DialIn, error) {
	if cfg.Authorize == nil {
		return nil, errors.New("appchannel: dial-in needs Authorize")
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &DialIn{mgr: m, cfg: cfg, ctx: ctx, cancel: cancel,
		pending: make(chan struct{}, maxDialInPending), sockets: map[string]net.Listener{}}, nil
}

// StartDialIn binds every address in addrs and accepts sessions on them. An
// address that fails to bind is reported; the others still serve.
func (m *Manager) StartDialIn(addrs []string, cfg DialInConfig) (*DialIn, error) {
	d, err := m.NewDialIn(cfg)
	if err != nil {
		return nil, err
	}
	if err := d.Reconcile(addrs); err != nil && len(d.Addrs()) == 0 {
		d.Close()
		return nil, err
	} else {
		return d, err
	}
}

// Reconcile makes the bound set equal addrs: it binds any address not yet
// bound (retrying earlier failures) and closes sockets for addresses no
// longer wanted, such as a tailnet address that changed.
func (d *DialIn) Reconcile(addrs []string) error {
	// Two at once would each see the same address missing and bind it twice.
	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return errors.New("appchannel: dial-in closed")
	}
	var stale []net.Listener
	for addr, ln := range d.sockets {
		if !slices.Contains(addrs, addr) {
			stale = append(stale, ln)
			delete(d.sockets, addr)
		}
	}
	var missing []string
	for _, addr := range addrs {
		if _, ok := d.sockets[addr]; !ok && !slices.Contains(missing, addr) {
			missing = append(missing, addr)
		}
	}
	d.mu.Unlock()
	for _, ln := range stale {
		slog.Info("appchannel: dial-in address withdrawn", "addr", ln.Addr().String())
		_ = ln.Close()
	}
	var errs []error
	for _, addr := range missing {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			errs = append(errs, fmt.Errorf("dial-in %s: %w", addr, err))
			continue
		}
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			_ = ln.Close()
			return errors.New("appchannel: dial-in closed")
		}
		d.sockets[addr] = ln
		d.mu.Unlock()
		slog.Info("appchannel: dial-in listening", "addr", ln.Addr().String())
		go d.acceptLoop(ln)
	}
	return errors.Join(errs...)
}

// Addrs reports the bound addresses.
func (d *DialIn) Addrs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.sockets))
	for _, ln := range d.sockets {
		out = append(out, ln.Addr().String())
	}
	slices.Sort(out)
	return out
}

// Close stops accepting and ends every dial-in session.
func (d *DialIn) Close() {
	d.mu.Lock()
	d.closed = true
	sockets := d.sockets
	d.sockets = map[string]net.Listener{}
	d.mu.Unlock()
	for _, ln := range sockets {
		_ = ln.Close()
	}
	d.cancel()
	for _, l := range d.mgr.KeyedListeners() {
		if l.dialIn {
			l.Stop()
		}
	}
}

func (d *DialIn) isClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

func (d *DialIn) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if !d.isClosed() && !errors.Is(err, net.ErrClosed) {
				slog.Warn("appchannel: dial-in accept ended", "addr", ln.Addr().String(), "error", err)
			}
			return
		}
		select {
		case d.pending <- struct{}{}:
			go d.handle(conn)
		default:
			slog.Warn("appchannel: dial-in refused: too many pending connections", "remote", conn.RemoteAddr().String())
			_ = conn.Close()
		}
	}
}

// checkDialInHello is the gate a dial-in hello must pass before its ack.
func checkDialInHello(h *Hello) error {
	if !bundleIDPattern.MatchString(h.BundleID) {
		return fmt.Errorf("dial-in hello needs a valid bundle_id, got %q", truncate(h.BundleID, 64))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (d *DialIn) handle(conn net.Conn) {
	released := false
	release := func() {
		if !released {
			released = true
			<-d.pending
		}
	}
	defer release()
	remote := conn.RemoteAddr()
	ctx, cancel := context.WithTimeout(d.ctx, dialInAuthorizeTimeout)
	deviceID, err := d.cfg.Authorize(ctx, conn)
	cancel()
	if err == nil && (!IsDialInDevice(deviceID) || deviceID == DialInTailnetPrefix || deviceID == DialInLANPrefix) {
		err = fmt.Errorf("authorizer returned %q, not a dial-in device id", deviceID)
	}
	if err != nil {
		slog.Warn("appchannel: dial-in refused", "remote", remote.String(), "local", conn.LocalAddr().String(), "error", err)
		_ = conn.Close()
		return
	}
	d.mu.Lock()
	full := d.live >= maxDialInSessions
	if !full {
		d.live++
	}
	d.mu.Unlock()
	if full {
		slog.Warn("appchannel: dial-in refused: session limit", "remote", remote.String(), "peer", deviceID)
		_ = conn.Close()
		return
	}
	defer func() {
		d.mu.Lock()
		d.live--
		d.mu.Unlock()
	}()
	id, err := newID()
	if err != nil {
		_ = conn.Close()
		return
	}
	sCtx, sCancel := context.WithCancel(d.ctx)
	defer sCancel()
	s := &Session{
		ID:            id,
		StartedAt:     time.Now(),
		conn:          conn,
		cancel:        sCancel,
		done:          make(chan struct{}),
		pending:       map[uint64]*pending{},
		stateCaptures: map[string]*StateCapture{},
		onProgress:    d.mgr.progressHook(),
		peerKey:       d.mgr.peerKeyHook(),
		onRequest:     d.mgr.requestHook(),
		requestSlots:  make(chan struct{}, maxAppRequests),
		globalSlots:   d.mgr.appSlots,
		DialIn:        true,
		Peer:          deviceID,
	}
	// Microphone audio is taken only from a device the Mac can vouch for: a
	// tailnet node, proved by tailscale whois. A loopback dial-in is any
	// process on this Mac, and a LAN one (SPYDER_DIAL_IN_ALLOW) is an
	// address, not a device.
	if strings.HasPrefix(deviceID, DialInTailnetPrefix) {
		s.commentary = d.mgr.commentary
	}
	gate := func(h *Hello) error {
		if d.ctx.Err() != nil { // closed during the handshake: no ack
			return errors.New("dial-in closed")
		}
		return checkDialInHello(h)
	}
	if err := s.handshakeChecked(gate); err != nil {
		slog.Warn("appchannel: dial-in handshake failed", "remote", remote.String(), "peer", deviceID, "error", err)
		_ = conn.Close()
		return
	}
	release()
	hello := s.HelloInfo()
	key := AppKey{DeviceID: deviceID, BundleID: hello.BundleID}
	l, err := d.mgr.dialInListener(key)
	if err != nil {
		slog.Warn("appchannel: dial-in refused", "remote", remote.String(), "peer", deviceID, "error", err)
		_ = conn.Close()
		return
	}
	s.listener = l
	slog.Info("appchannel: dial-in session", "session_id", id, "peer", deviceID,
		"bundle_id", key.BundleID, "app_version", hello.AppVersion)
	l.serve(sCtx, s)
	// A dial-in key exists only while its app is connected: an admitted peer
	// cycling bundle ids cannot leave listeners behind.
	l.stopIfIdle()
}

// stopIfIdle stops a dial-in listener with no session and none joining.
// The check and the stop are one step under the manager lock, which
// dialInListener also holds to hand the listener out: a reconnect that has
// just joined is never stopped under it, and one arriving after gets a new
// listener.
func (l *Listener) stopIfIdle() {
	l.mgr.mu.Lock()
	l.mu.Lock()
	idle := len(l.sessions) == 0 && l.joining == 0
	if idle {
		l.stopped = true
	}
	l.mu.Unlock()
	l.mgr.mu.Unlock()
	if idle {
		l.Stop()
	}
}

// dialInListener returns the socketless keyed listener a dial-in session
// joins, creating one when none is live. It never returns a launch
// listener.
func (m *Manager) dialInListener(key AppKey) (*Listener, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.keyed[key]; ok {
		if !l.dialIn {
			return nil, fmt.Errorf("appchannel: %v belongs to a launched app", key)
		}
		l.mu.Lock()
		stopped := l.stopped
		if !stopped {
			l.joining++
		}
		l.mu.Unlock()
		if !stopped {
			return l, nil
		}
		// Stopping: replace it. stop only deletes the entry it owns.
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	l := &Listener{ID: id, Key: key, mgr: m, cancel: func() {}, done: make(chan struct{}),
		lastTouched: time.Now(), dialIn: true, joining: 1}
	m.keyed[key] = l
	return l, nil
}

// IsDialIn reports whether this listener keys dial-in sessions.
func (l *Listener) IsDialIn() bool { return l.dialIn }

// serve registers an accepted, handshaken session and runs it to the end.
// Shared by the launch listener and the dial-in port so both paths keep
// one bookkeeping. A listener already stopping refuses the session.
func (l *Listener) serve(ctx context.Context, s *Session) {
	id := s.ID
	// The manager notes the session before the listener lists it, so anyone
	// who finds it on the listener (a tool call, stopIfIdle) already finds it
	// live in the manager's table and its DialInWatches — never the reverse.
	// (Manager lock, then listener lock, as stopIfIdle takes them.)
	l.mgr.mu.Lock()
	l.mgr.sessions[id] = s
	l.mgr.noteLiveLocked(s)
	l.mgr.mu.Unlock()
	l.mu.Lock()
	if s.DialIn && l.dialIn {
		l.joining-- // taken or refused here, either way no longer joining
	}
	if l.stopped {
		l.mu.Unlock()
		l.mgr.mu.Lock()
		delete(l.mgr.sessions, id)
		l.mgr.mu.Unlock()
		slog.Info("appchannel: session refused: listener stopped", "session_id", id, "listener_id", l.ID)
		_ = s.conn.Close()
		return
	}
	l.sessions = append(l.sessions, s)
	l.lastTouched = time.Now()
	if s.DialIn {
		l.accepted++
		l.lastAttempt = time.Now()
		l.lastRemote = s.conn.RemoteAddr().String()
	}
	l.mu.Unlock()
	l.mgr.sessionEvent("connected", s)

	s.readLoop(ctx)

	// Session ended; reap from manager and from this listener's session
	// list. Bump lastTouched so the idle reaper starts the TTL clock from
	// the disconnect.
	l.mgr.mu.Lock()
	delete(l.mgr.sessions, id)
	l.mgr.noteEndedLocked(id, l.Key)
	l.mgr.mu.Unlock()
	l.mu.Lock()
	for i, ls := range l.sessions {
		if ls == s {
			l.sessions = append(l.sessions[:i], l.sessions[i+1:]...)
			break
		}
	}
	l.lastTouched = time.Now()
	l.mu.Unlock()
	l.mgr.sessionEvent("disconnected", s)
}
