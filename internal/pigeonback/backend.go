// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package pigeonback makes the spyder daemon a pigeon backend (🎯T93.2).
//
// A player binds once to a daemon (the pigeon pairing ceremony) and can then
// play any stream server registered with that daemon. Pigeon carries only
// player ↔ spyder; ge game servers keep reaching spyder over loopback
// WebSocket (internal/streamrelay), and each pigeon `wire/<server>` stream is
// bridged into the relay exactly as a `/ws/wire?name=<server>` WebSocket is.
//
// Per accepted pigeon session the player opens two kinds of reliable stream:
//
//   - "catalog": spyder sends {"v":1,"servers":[{"name","orientation"?,
//     "transports"?}]} at once and again whenever the server set changes.
//   - "wire/<server>": the player's wire for one server, in the fragment
//     framing of framing.go.
package pigeonback

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/marcelocantos/pigeon"
	"github.com/marcelocantos/pigeon/crypto"
	"github.com/marcelocantos/pigeon/pairing"

	"github.com/marcelocantos/spyder/internal/streamrelay"
)

// Stream names: the contract with the player (🎯T93.3).
const (
	CatalogStream    = "catalog"
	WireStreamPrefix = "wire/"
	CatalogVersion   = 1
)

// DefaultRelayURL is the public pigeon relay.
const DefaultRelayURL = "https://carrier-pigeon.fly.dev"

// StreamRelay is the part of *streamrelay.Relay the backend uses.
type StreamRelay interface {
	Catalog() []streamrelay.CatalogEntry
	WatchCatalog() (<-chan struct{}, func())
	AttachPlayer(ctx context.Context, name string, c streamrelay.MsgConn, playerRemote string) error
}

// Config configures a Backend.
type Config struct {
	// StreamRelay is the loopback relay whose servers players can play.
	StreamRelay StreamRelay
	// StateDir holds identity.json and bindings.json.
	StateDir string
	// RelayURL is the pigeon relay; "" disables the pigeon path (the
	// backend still lists and revokes stored bindings).
	RelayURL string
	// TLS for the relay dials; nil ⇒ system roots.
	TLS *tls.Config
	// Token is an optional relay bearer token.
	Token string
	// LAN starts a direct-path QUIC listener (pigeon LAN upgrade).
	LAN bool
	// LANAddr is the LAN listener's bind address; "" ⇒ every interface on
	// a free port, advertised at the machine's LAN IP.
	LANAddr string
	// TokenTTL bounds each pairing token; 0 ⇒ pigeon's default (5 min).
	TokenTTL time.Duration
}

// Backend is the daemon's pigeon backend.
type Backend struct {
	cfg      Config
	identity crypto.Identity
	store    *bindingStore

	ctx    context.Context // lives until Close
	cancel context.CancelFunc

	mu         sync.Mutex
	registered bool
	instanceID string
	lastErr    string
	lanAddr    string
	sessions   map[string]map[*pigeon.Session]struct{} // live sessions by peer
	pairer     *pairing.Pairer
	ceremonies map[string]*ceremony
	// afterLookup, when set, runs after a successful lookup and before the
	// session is accepted: a test seam for revoking in that window.
	afterLookup func(peer string)
	beginning   int // BeginPairing calls holding a ceremony slot, not yet in ceremonies
}

// IdentityPath and BindingsPath name the files under StateDir.
func IdentityPath(stateDir string) string { return filepath.Join(stateDir, "identity.json") }
func BindingsPath(stateDir string) string { return filepath.Join(stateDir, "bindings.json") }

// New loads (or creates) the identity and loads the stored bindings. It
// does no network I/O; Run registers with the relay.
func New(cfg Config) (*Backend, error) {
	if cfg.StateDir == "" {
		return nil, errors.New("pigeonback: StateDir required")
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	id, err := crypto.NewFileIdentity(IdentityPath(cfg.StateDir))
	if err != nil {
		return nil, fmt.Errorf("pigeon identity: %w", err)
	}
	st, err := loadBindingStore(BindingsPath(cfg.StateDir), id.PublicKey())
	if err != nil {
		return nil, fmt.Errorf("pigeon bindings: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Backend{
		cfg: cfg, identity: id, store: st, ctx: ctx, cancel: cancel,
		instanceID: crypto.InstanceIDFromPublicKey(id.PublicKey()),
		sessions:   map[string]map[*pigeon.Session]struct{}{},
		ceremonies: map[string]*ceremony{},
	}, nil
}

// Enabled reports whether a relay is configured.
func (b *Backend) Enabled() bool { return b != nil && b.cfg.RelayURL != "" }

// Status is the backend's state for `spyder pairings`.
type Status struct {
	Enabled    bool   `json:"enabled"`
	Relay      string `json:"relay,omitempty"`
	InstanceID string `json:"instance_id"`
	Registered bool   `json:"registered"`
	// TokenConfigured reports whether a relay registration token is set.
	// Never the token itself.
	TokenConfigured bool          `json:"token_configured"`
	LastError       string        `json:"last_error,omitempty"`
	LANAddr         string        `json:"lan_addr,omitempty"`
	Bindings        []BindingInfo `json:"bindings"`
}

// Status reports registration state and the bound players.
func (b *Backend) Status() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Status{
		Enabled: b.Enabled(), Relay: b.cfg.RelayURL, InstanceID: b.instanceID,
		Registered: b.registered, TokenConfigured: b.cfg.Token != "", LastError: b.lastErr, LANAddr: b.lanAddr,
		Bindings: b.store.list(),
	}
}

// Connected reports how many live sessions a bound player has.
func (b *Backend) Connected(peer string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sessions[peer])
}

// Revoke unbinds a player and ends its live sessions. It reports whether
// the player was bound.
func (b *Backend) Revoke(peer string) (bool, error) {
	ok, err := b.store.remove(peer)
	if err != nil {
		return ok, err
	}
	b.mu.Lock()
	var live []*pigeon.Session
	for s := range b.sessions[peer] {
		live = append(live, s)
	}
	b.mu.Unlock()
	for _, s := range live {
		go s.Close()
	}
	if ok {
		slog.Info("pigeon: binding revoked", "peer", peer, "sessions_closed", len(live))
	}
	return ok, nil
}

// Close stops the backend: pairing ceremonies, sessions and registration.
func (b *Backend) Close() {
	b.cancel()
	b.mu.Lock()
	p := b.pairer
	b.pairer = nil
	b.mu.Unlock()
	if p != nil {
		_ = p.Close()
	}
}

// Registration retry and liveness tuning.
var (
	registerBackoffMin = time.Second
	registerBackoffMax = time.Minute
	registerSlow       = 15 * time.Second
	// A Listener whose listen pool stays empty this long has lost the
	// relay (pigeon's Listener does not report control-connection loss),
	// so the backend re-registers.
	listenPoolCheck     = 10 * time.Second
	listenPoolLostAfter = 3
)

// Run registers with the relay and serves paired players until ctx ends.
// Failure to reach the relay never returns an error: it is logged, kept in
// Status, and retried with backoff.
func (b *Backend) Run(parent context.Context) {
	defer b.Close()
	if !b.Enabled() {
		slog.Info("pigeon: disabled (no relay configured)")
		<-parent.Done()
		return
	}
	stop := context.AfterFunc(parent, b.cancel)
	defer stop()
	ctx := b.ctx

	var lan *pigeon.LANServer
	if b.cfg.LAN {
		var err error
		lan, err = pigeon.NewLANServer(b.cfg.LANAddr, nil)
		if err != nil {
			slog.Warn("pigeon: LAN listener unavailable; relay path only", "error", err)
			lan = nil
		} else {
			defer lan.Close()
			b.mu.Lock()
			b.lanAddr = lan.Addr()
			b.mu.Unlock()
		}
	}

	backoff := registerBackoffMin
	for ctx.Err() == nil {
		// Register's context also scopes the Listener, so it cannot carry a
		// timeout; flag a relay that is slow to answer instead.
		slow := time.AfterFunc(registerSlow, func() {
			b.setRegistered(false, "relay not answering (registration pending)")
		})
		lis, id, err := pigeon.Register(ctx, &pigeon.RegisterArgs{
			Identity: b.identity,
			Pairing:  b.lookup,
			Relay:    b.cfg.RelayURL,
			TLS:      b.cfg.TLS,
			Token:    b.cfg.Token,
			LAN:      lan,
		})
		slow.Stop()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.setRegistered(false, err.Error())
			slog.Warn("pigeon: relay registration failed; retrying", "relay", b.cfg.RelayURL, "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, registerBackoffMax)
			continue
		}
		backoff = registerBackoffMin
		b.mu.Lock()
		b.instanceID = id
		b.mu.Unlock()
		b.setRegistered(true, "")
		slog.Info("pigeon: backend ready", "relay", b.cfg.RelayURL, "instance_id", id, "lan", b.lanAddrSnapshot(), "bindings", len(b.store.list()))
		b.serveListener(ctx, lis)
		_ = lis.Close()
		b.setRegistered(false, "relay connection lost")
	}
}

func (b *Backend) lanAddrSnapshot() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lanAddr
}

func (b *Backend) setRegistered(ok bool, lastErr string) {
	b.mu.Lock()
	b.registered = ok
	b.lastErr = lastErr
	b.mu.Unlock()
}

// lookup is pigeon's record lookup for a connecting client.
func (b *Backend) lookup(peer string) (*crypto.PairingRecord, error) {
	if rec, ok := b.store.record(peer); ok {
		if b.afterLookup != nil {
			b.afterLookup(peer)
		}
		return rec, nil
	}
	return nil, fmt.Errorf("player %s is not bound to this spyder", peer)
}

// serveListener accepts sessions until ctx ends or the relay is lost.
func (b *Backend) serveListener(ctx context.Context, lis *pigeon.Listener) {
	lctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		empty := 0
		t := time.NewTicker(listenPoolCheck)
		defer t.Stop()
		for {
			select {
			case <-lctx.Done():
				return
			case <-t.C:
			}
			if lis.ParkedListenCount() == 0 {
				empty++
			} else {
				empty = 0
			}
			if empty >= listenPoolLostAfter {
				slog.Warn("pigeon: no listens parked at the relay; re-registering")
				stop()
				return
			}
		}
	}()
	for {
		sess, err := lis.Accept(lctx)
		if err != nil {
			if lctx.Err() != nil {
				return
			}
			if errors.Is(err, pigeon.ErrHandshake) || errors.Is(err, pigeon.ErrUnknownPeer) {
				slog.Info("pigeon: refused client", "error", err)
				continue
			}
			slog.Warn("pigeon: accept", "error", err)
			return
		}
		go b.serveSession(ctx, sess)
	}
}

func (b *Backend) track(peer string, s *pigeon.Session, add bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if add {
		if b.sessions[peer] == nil {
			b.sessions[peer] = map[*pigeon.Session]struct{}{}
		}
		b.sessions[peer][s] = struct{}{}
		return
	}
	delete(b.sessions[peer], s)
	if len(b.sessions[peer]) == 0 {
		delete(b.sessions, peer)
	}
}

// serveSession serves one paired player until either side ends the session.
func (b *Backend) serveSession(ctx context.Context, sess *pigeon.Session) {
	peer := sess.PeerID()
	b.track(peer, sess, true)
	defer b.track(peer, sess, false)
	// The binding lookup ran before the session was tracked. A Revoke in
	// between removed the binding but found no session to close. Tracking
	// first and checking the store second closes that window: either
	// Revoke sees this session, or this check sees the revoke.
	if !b.store.has(peer) {
		slog.Info("pigeon: binding revoked while the session was connecting; closing it", "peer", peer)
		_ = sess.Close()
		return
	}
	slog.Info("pigeon: player connected", "peer", peer, "lan", sess.UsingLAN())
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-sess.Done():
		case <-sctx.Done():
		}
		cancel()
	}()
	b.ServeSession(sctx, sess)
	_ = sess.Close()
	slog.Info("pigeon: player disconnected", "peer", peer, "reason", sess.Err())
}

// ServeSession runs the catalog and wire streams of one session until ctx
// ends. Exported so tests can drive a Session from any carrier.
func (b *Backend) ServeSession(ctx context.Context, sess *pigeon.Session) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); b.acceptCatalogs(ctx, sess) }()
	go func() { defer wg.Done(); b.manageWires(ctx, sess) }()
	wg.Wait()
}

// CatalogMessage is the payload of the catalog stream.
type CatalogMessage struct {
	V       int                        `json:"v"`
	Servers []streamrelay.CatalogEntry `json:"servers"`
}

func (b *Backend) catalogJSON() []byte {
	servers := b.cfg.StreamRelay.Catalog()
	if servers == nil {
		servers = []streamrelay.CatalogEntry{}
	}
	data, _ := json.Marshal(CatalogMessage{V: CatalogVersion, Servers: servers})
	return data
}

func (b *Backend) acceptCatalogs(ctx context.Context, sess *pigeon.Session) {
	for {
		st, err := sess.AcceptStream(ctx, CatalogStream)
		if err != nil {
			return
		}
		go b.serveCatalog(ctx, st)
	}
}

// serveCatalog pushes the catalogue now and after every change, until the
// player closes the stream or the session ends.
func (b *Backend) serveCatalog(ctx context.Context, st *pigeon.Stream) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	changed, unwatch := b.cfg.StreamRelay.WatchCatalog()
	defer unwatch()
	go func() {
		// The player sends nothing; Recv ends when it closes the stream.
		for {
			if _, err := st.Recv(ctx); err != nil {
				cancel()
				return
			}
		}
	}()
	var last []byte
	for {
		msg := b.catalogJSON()
		if string(msg) != string(last) {
			if err := st.Send(msg); err != nil {
				_ = st.Reset()
				return
			}
			last = msg
		}
		select {
		case <-ctx.Done():
			_ = st.Close()
			return
		case <-changed:
		}
	}
}

// manageWires keeps one AcceptStream loop for `wire/<name>` per registered
// server (pigeon matches streams by exact name), following the catalogue.
func (b *Backend) manageWires(ctx context.Context, sess *pigeon.Session) {
	changed, unwatch := b.cfg.StreamRelay.WatchCatalog()
	defer unwatch()
	loops := map[string]context.CancelFunc{}
	defer func() {
		for _, stop := range loops {
			stop()
		}
	}()
	for {
		want := map[string]bool{}
		for _, e := range b.cfg.StreamRelay.Catalog() {
			want[e.Name] = true
		}
		for name, stop := range loops {
			if !want[name] {
				stop()
				delete(loops, name)
			}
		}
		for name := range want {
			if _, ok := loops[name]; ok {
				continue
			}
			if !validWireName(name) {
				slog.Warn("pigeon: server name too long for a wire stream; not offered over pigeon", "server", name)
				loops[name] = func() {}
				continue
			}
			lctx, stop := context.WithCancel(ctx)
			loops[name] = stop
			go b.acceptWires(lctx, ctx, sess, name)
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

// maxStreamName is pigeon's stream-name limit (MaxStreamNameLen).
const maxStreamName = 64

func validWireName(name string) bool {
	return name != "" && len(WireStreamPrefix)+len(name) <= maxStreamName
}

// acceptWires accepts wire streams for one server while it is registered;
// each bridge runs under the session context so it outlives a catalogue
// blip (the relay itself ends sessions of a departed server).
func (b *Backend) acceptWires(lctx, sctx context.Context, sess *pigeon.Session, name string) {
	for {
		st, err := sess.AcceptStream(lctx, WireStreamPrefix+name)
		if err != nil {
			return
		}
		go b.bridgeWire(sctx, sess.PeerID(), name, st)
	}
}

// bridgeWire runs one player wire through the relay, exactly as a
// /ws/wire?name=<name> WebSocket would.
func (b *Backend) bridgeWire(ctx context.Context, peer, name string, st *pigeon.Stream) {
	conn := newStreamConn(ctx, st)
	err := b.cfg.StreamRelay.AttachPlayer(ctx, name, conn, streamrelay.PigeonRemotePrefix+peer)
	if errors.Is(err, streamrelay.ErrNoSuchServer) {
		slog.Info("pigeon: wire for unknown server", "peer", peer, "server", name)
		_ = conn.CloseNow()
	}
}
