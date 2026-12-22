// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"
)

// DefaultDialInPort is the standard port a development build dials when its
// build baked in spyder's address. The connection carries the same frames,
// hello and RPCs as a spyder-launched app channel; only who opens it differs.
const DefaultDialInPort = 3033

// DialInConfig decides who may dial in and which (device, bundle) key their
// session lands under. Both callbacks are required.
type DialInConfig struct {
	// Authorize runs on the remote address before a single byte is read.
	// It returns a peer label for logs and listings, or an error to drop
	// the connection.
	Authorize func(ctx context.Context, remote net.Addr) (peer string, err error)
	// Resolve names the device for an authorised peer's hello. The bundle
	// id always comes from the hello.
	Resolve func(remote net.Addr, peer string, h *Hello) (deviceID string)
}

// DialIn is the running set of dial-in sockets.
type DialIn struct {
	mgr *Manager
	cfg DialInConfig

	mu      sync.Mutex
	sockets []net.Listener
	closed  bool
}

// StartDialIn binds every address in addrs and accepts sessions on them. An
// address that fails to bind is reported; the others still serve.
func (m *Manager) StartDialIn(addrs []string, cfg DialInConfig) (*DialIn, error) {
	if cfg.Authorize == nil || cfg.Resolve == nil {
		return nil, errors.New("appchannel: dial-in needs Authorize and Resolve")
	}
	d := &DialIn{mgr: m, cfg: cfg}
	var errs []error
	for _, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			errs = append(errs, fmt.Errorf("dial-in %s: %w", addr, err))
			continue
		}
		d.sockets = append(d.sockets, ln)
		slog.Info("appchannel: dial-in listening", "addr", ln.Addr().String())
		go d.acceptLoop(ln)
	}
	if len(d.sockets) == 0 {
		return nil, errors.Join(errs...)
	}
	return d, errors.Join(errs...)
}

// Addrs reports the bound addresses.
func (d *DialIn) Addrs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.sockets))
	for _, ln := range d.sockets {
		out = append(out, ln.Addr().String())
	}
	return out
}

// Close stops accepting. Live sessions stay until their keyed listener stops.
func (d *DialIn) Close() {
	d.mu.Lock()
	d.closed = true
	sockets := d.sockets
	d.mu.Unlock()
	for _, ln := range sockets {
		_ = ln.Close()
	}
}

func (d *DialIn) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			d.mu.Lock()
			closed := d.closed
			d.mu.Unlock()
			if !closed {
				slog.Warn("appchannel: dial-in accept ended", "addr", ln.Addr().String(), "error", err)
			}
			return
		}
		go d.handle(conn)
	}
}

func (d *DialIn) handle(conn net.Conn) {
	remote := conn.RemoteAddr()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	peer, err := d.cfg.Authorize(ctx, remote)
	cancel()
	if err != nil {
		slog.Warn("appchannel: dial-in refused", "remote", remote.String(), "error", err)
		_ = conn.Close()
		return
	}
	id, err := newID()
	if err != nil {
		_ = conn.Close()
		return
	}
	sCtx, sCancel := context.WithCancel(context.Background())
	s := &Session{
		ID:            id,
		StartedAt:     time.Now(),
		conn:          conn,
		cancel:        sCancel,
		done:          make(chan struct{}),
		pending:       map[uint64]*pending{},
		stateCaptures: map[string]*StateCapture{},
		onProgress:    d.mgr.progressHook(),
		DialIn:        true,
		Peer:          peer,
	}
	if err := s.handshake(); err != nil {
		slog.Warn("appchannel: dial-in handshake failed", "remote", remote.String(), "peer", peer, "error", err)
		sCancel()
		_ = conn.Close()
		return
	}
	hello := s.HelloInfo()
	if hello.BundleID == "" {
		slog.Warn("appchannel: dial-in hello has no bundle_id", "remote", remote.String(), "app_name", hello.AppName)
		sCancel()
		_ = conn.Close()
		return
	}
	key := AppKey{DeviceID: d.cfg.Resolve(remote, peer, hello), BundleID: hello.BundleID}
	l := d.mgr.dialInListener(key)
	s.listener = l
	s.Owner = l.Owner
	s.Port = l.Port
	slog.Info("appchannel: dial-in session", "session_id", id, "peer", peer,
		"device_id", key.DeviceID, "bundle_id", key.BundleID, "app_version", hello.AppVersion)
	l.serve(sCtx, s)
}

// dialInListener returns the keyed listener a dial-in session joins,
// creating a socketless one when spyder has not launched this app.
func (m *Manager) dialInListener(key AppKey) *Listener {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.keyed[key]; ok {
		return l
	}
	id, _ := newID()
	_, cancel := context.WithCancel(context.Background())
	l := &Listener{ID: id, Key: key, mgr: m, cancel: cancel, done: make(chan struct{}),
		lastTouched: time.Now(), dialIn: true}
	m.keyed[key] = l
	return l
}

// bindIfDialInOnly gives a socketless dial-in listener a real port when a
// spyder launch for the same key needs SPYDER_APP_CHANNEL.
func (l *Listener) bindIfDialInOnly(lan bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listener != nil || l.stopped {
		return nil
	}
	host := "127.0.0.1:0"
	if lan {
		host = "0.0.0.0:0"
	}
	ln, err := net.Listen("tcp4", host)
	if err != nil {
		return fmt.Errorf("appchannel: listen: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.listener, l.cancel, l.lan = ln, cancel, lan
	l.Port = ln.Addr().(*net.TCPAddr).Port
	go l.acceptLoop(ctx)
	return nil
}

// serve registers an accepted, handshaken session and runs it to the end.
// Shared by the launch listener and the dial-in port so both paths keep
// one bookkeeping.
func (l *Listener) serve(ctx context.Context, s *Session) {
	id := s.ID
	l.mu.Lock()
	l.sessions = append(l.sessions, s)
	l.lastTouched = time.Now()
	if s.DialIn {
		l.accepted++
		l.lastAttempt = time.Now()
		l.lastRemote = s.conn.RemoteAddr().String()
	}
	l.mu.Unlock()
	l.mgr.mu.Lock()
	l.mgr.sessions[id] = s
	l.mgr.mu.Unlock()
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
