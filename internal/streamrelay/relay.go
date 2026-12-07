// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package streamrelay is spyder's dev H.264 stream relay (🎯T91.4 / T92.2) —
// the payload-agnostic middle-man between a ge game SERVER
// and a PLAYER. It speaks ge's existing brokered wire so a ge server only has
// to repoint its connect URL to spyder:
//
//   - server control  : GET /ws/server?name=<name>   (WebSocket, JSON text)
//   - per-session wire : GET /ws/server/wire/<id>     (WebSocket, binary)
//   - browser player   : GET /stream/player/<name>    (WebSocket, binary)
//
// When a player connects, the relay allocates a session id, tells the server
// {"type":"player_attached","session_id":id} on its control socket; the server
// dials back the matching wire, and the relay pipes frames wire→player and
// input player→wire verbatim (it never decodes — ge owns the codec). On player
// disconnect it sends {"type":"player_detached"}. LAN/trusted dev only.
//
// 🎯T96: attach/detach logs and GET /stream/sessions expose peer remotes,
// path class (loopback|lan|public|unknown), and rolling byte/frame counters
// so lag can be attributed without packet capture.
package streamrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// maxFrameBytes bounds a single wire message (H.264 access unit or input).
const maxFrameBytes = 16 << 20

// A server must open the wire after player_attached promptly. A missing wire
// must not leave an accepted player and catalogue entry alive indefinitely.
const wireAttachTimeout = 3 * time.Second

// ErrNoSuchServer is returned by AttachPlayer when no streaming server is
// registered under the requested name.
var ErrNoSuchServer = errors.New("no such streaming server")

// MsgConn is one player's message-framed connection: a WebSocket for the
// browser and native players, or a pigeon stream (🎯T93.2). Each Read
// returns one whole wire message; each Write sends one.
type MsgConn interface {
	Read(ctx context.Context) (websocket.MessageType, []byte, error)
	Write(ctx context.Context, typ websocket.MessageType, data []byte) error
	// CloseNow tears the connection down without a close handshake, so a
	// blocked Read returns promptly.
	CloseNow() error
	// Close ends the connection cleanly.
	Close(code websocket.StatusCode, reason string) error
}

// Relay orchestrates server/player pairing and byte-piping.
type Relay struct {
	mu       sync.Mutex
	servers  map[string]*serverConn // by advertised name
	sessions map[string]*session    // by session id
	seq      uint64

	// watchers are signalled whenever the server catalogue (names,
	// orientation, transports) changes (🎯T93.2).
	watchers map[int]chan struct{}
	watchSeq int

	// sampleInterval is how often each session's bandwidth is recorded
	// (🎯T283); ended keeps the summaries of sessions that have ended.
	sampleInterval time.Duration
	ended          endedStats
}

// New returns an empty relay.
func New() *Relay {
	return &Relay{servers: map[string]*serverConn{}, sessions: map[string]*session{}, watchers: map[int]chan struct{}{},
		sampleInterval: DefaultSampleInterval}
}

// CatalogEntry is one registered streaming server as advertised to remote
// players (🎯T93.2). Orientation and Transports are empty when the server's
// hello did not carry them.
type CatalogEntry struct {
	Name        string   `json:"name"`
	Orientation string   `json:"orientation,omitempty"`
	Transports  []string `json:"transports,omitempty"`
}

// Catalog lists the registered streaming servers, sorted by name.
func (r *Relay) Catalog() []CatalogEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]CatalogEntry, 0, len(r.servers))
	for name, sc := range r.servers {
		e := CatalogEntry{Name: name, Orientation: sc.orientation}
		if len(sc.transports) > 0 {
			e.Transports = append([]string(nil), sc.transports...)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// WatchCatalog returns a channel that receives a signal (coalesced; buffer
// one) after every catalogue change, and a function that stops the watch.
func (r *Relay) WatchCatalog() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	r.mu.Lock()
	r.watchSeq++
	id := r.watchSeq
	r.watchers[id] = ch
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		delete(r.watchers, id)
		r.mu.Unlock()
	}
}

// catalogChangedLocked signals every catalogue watcher. Callers hold r.mu.
func (r *Relay) catalogChangedLocked() {
	for _, ch := range r.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

type serverConn struct {
	name     string
	sideband *websocket.Conn
	remote   string // sideband peer (http.Request.RemoteAddr)
	writeMu  sync.Mutex
	// cancel aborts the sideband drain loop (used on same-name replace).
	cancel context.CancelFunc
	// orientation is optional sideband hello advertisement (🎯T100.4):
	// "portrait" | "landscape" | "any" | "".
	orientation string
	// transports is the optional hello "transports" list (🎯T93.2),
	// e.g. ["cmdstream","h264"]; nil when not advertised.
	transports []string
}

func (s *serverConn) send(ctx context.Context, v any) error {
	b, _ := json.Marshal(v)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.sideband.Write(ctx, websocket.MessageText, b)
}

// hopRates tracks lifetime totals plus a ~1s rolling window of message
// counts/sizes for one pipe direction. Opaque pipe telemetry: every WebSocket
// message is one "frame" (video AU or input blob) — no codec decode required.
type hopRates struct {
	frames atomic.Uint64
	bytes  atomic.Uint64
	maxSz  atomic.Uint64
	lastSz atomic.Uint64

	mu        sync.Mutex
	winStart  time.Time
	winFrames uint64
	winBytes  uint64
	// Last completed ≥1s window (0 until the first window closes).
	fps1s         float64
	bytesPerSec1s float64
}

func (h *hopRates) note(n int) {
	if n < 0 {
		n = 0
	}
	sz := uint64(n)
	h.frames.Add(1)
	h.bytes.Add(sz)
	h.lastSz.Store(sz)
	for {
		old := h.maxSz.Load()
		if sz <= old || h.maxSz.CompareAndSwap(old, sz) {
			break
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.winStart.IsZero() {
		h.winStart = now
	}
	h.winFrames++
	h.winBytes += sz
	if d := now.Sub(h.winStart); d >= time.Second {
		sec := d.Seconds()
		if sec > 0 {
			h.fps1s = float64(h.winFrames) / sec
			h.bytesPerSec1s = float64(h.winBytes) / sec
		}
		h.winFrames = 0
		h.winBytes = 0
		h.winStart = now
	}
}

func (h *hopRates) snapshot(age time.Duration) (frames, bytes, maxSz, lastSz uint64, fps1s, bps1s, fpsAvg, bpsAvg float64) {
	frames = h.frames.Load()
	bytes = h.bytes.Load()
	maxSz = h.maxSz.Load()
	lastSz = h.lastSz.Load()
	h.mu.Lock()
	fps1s = h.fps1s
	bps1s = h.bytesPerSec1s
	// If the current window is already ≥250ms and we have samples, expose a
	// partial window so early GETs are not stuck at 0 until the first full second.
	if fps1s == 0 && h.winFrames > 0 && !h.winStart.IsZero() {
		if d := time.Since(h.winStart); d >= 250*time.Millisecond {
			sec := d.Seconds()
			if sec > 0 {
				fps1s = float64(h.winFrames) / sec
				bps1s = float64(h.winBytes) / sec
			}
		}
	}
	h.mu.Unlock()
	if sec := age.Seconds(); sec > 0 {
		fpsAvg = float64(frames) / sec
		bpsAvg = float64(bytes) / sec
	}
	return
}

type session struct {
	id           string
	server       *serverConn
	player       MsgConn
	playerRemote string
	wireRemote   string // set when the server opens the per-session wire
	wireCh       chan *websocket.Conn
	cancel       context.CancelFunc // ends the wire wait and both relay handlers
	done         <-chan struct{}
	started      time.Time

	s2p hopRates // server → player (video messages)
	p2s hopRates // player → server (input messages)

	stats sampler // per-second history (🎯T283)
}

func (s *session) noteS2P(n int) { s.s2p.note(n) }
func (s *session) noteP2S(n int) { s.p2s.note(n) }

// ServerInfo is a connected streaming server (for the dashboard catalogue).
type ServerInfo struct {
	Name      string    `json:"name"`
	Sessions  int       `json:"sessions"`
	Remote    string    `json:"remote,omitempty"`
	PathClass PathClass `json:"path_class,omitempty"`
}

// SessionInfo is a live player↔server pairing with hop telemetry (🎯T96).
// Rates need no codec: each WebSocket binary message is one counted "frame".
type SessionInfo struct {
	ID              string    `json:"session_id"`
	ServerName      string    `json:"server_name"`
	PlayerRemote    string    `json:"player_remote"`
	PlayerPathClass PathClass `json:"player_path_class"`
	ServerRemote    string    `json:"server_remote"`
	ServerPathClass PathClass `json:"server_path_class"`
	WireRemote      string    `json:"wire_remote,omitempty"`
	WirePathClass   PathClass `json:"wire_path_class,omitempty"`
	AgeMs           int64     `json:"age_ms"`

	// Lifetime totals (server → player / player → server).
	FramesS2P uint64 `json:"frames_s2p"`
	BytesS2P  uint64 `json:"bytes_s2p"`
	FramesP2S uint64 `json:"frames_p2s"`
	BytesP2S  uint64 `json:"bytes_p2s"`

	// Size extremes for the video direction (opaque message length).
	MaxFrameBytesS2P  uint64 `json:"max_frame_bytes_s2p"`
	LastFrameBytesS2P uint64 `json:"last_frame_bytes_s2p"`
	AvgFrameBytesS2P  uint64 `json:"avg_frame_bytes_s2p,omitempty"`

	// Lifetime average rates since session start.
	FPSAvgS2P         float64 `json:"fps_avg_s2p"`
	BytesPerSecAvgS2P float64 `json:"bytes_per_sec_avg_s2p"`
	FPSAvgP2S         float64 `json:"fps_avg_p2s"`
	BytesPerSecAvgP2S float64 `json:"bytes_per_sec_avg_p2s"`

	// ~1s rolling window rates (best for spotting hitch windows).
	FPS1sS2P         float64 `json:"fps_1s_s2p"`
	BytesPerSec1sS2P float64 `json:"bytes_per_sec_1s_s2p"`
	FPS1sP2S         float64 `json:"fps_1s_p2s"`
	BytesPerSec1sP2S float64 `json:"bytes_per_sec_1s_p2s"`
}

// ServerOrientation returns the optional orientation advertised on the
// server's sideband hello (🎯T100.4), or "" if unknown / not registered.
func (r *Relay) ServerOrientation(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sc := r.servers[name]; sc != nil {
		return sc.orientation
	}
	return ""
}

// parseHelloOrientation extracts orientation from a sideband JSON hello, e.g.
// {"type":"hello","name":"tiltbuggy","orientation":"landscape"}.
func parseHelloOrientation(data []byte) string {
	var msg struct {
		Type        string `json:"type"`
		Orientation string `json:"orientation"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return ""
	}
	if msg.Type != "hello" && msg.Orientation == "" {
		// Accept orientation on any sideband JSON object.
	}
	o := strings.ToLower(strings.TrimSpace(msg.Orientation))
	switch o {
	case "portrait", "landscape", "any":
		return o
	default:
		return ""
	}
}

// parseHelloTransports extracts an optional "transports" string list from a
// sideband JSON message (🎯T93.2). Unknown shapes yield nil.
func parseHelloTransports(data []byte) []string {
	var msg struct {
		Transports []string `json:"transports"`
	}
	if err := json.Unmarshal(data, &msg); err != nil || len(msg.Transports) == 0 {
		return nil
	}
	var out []string
	for _, t := range msg.Transports {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Servers lists connected streaming servers.
func (r *Relay) Servers() []ServerInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := map[string]int{}
	for _, s := range r.sessions {
		counts[s.server.name]++
	}
	out := make([]ServerInfo, 0, len(r.servers))
	for name, sc := range r.servers {
		out = append(out, ServerInfo{
			Name:      name,
			Sessions:  counts[name],
			Remote:    sc.remote,
			PathClass: ClassifyRemote(sc.remote),
		})
	}
	return out
}

// Sessions returns live pairings with hop telemetry.
func (r *Relay) Sessions() []SessionInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	out := make([]SessionInfo, 0, len(r.sessions))
	for _, s := range r.sessions {
		age := now.Sub(s.started)
		fS2P, bS2P, maxS2P, lastS2P, fps1sS2P, bps1sS2P, fpsAvgS2P, bpsAvgS2P := s.s2p.snapshot(age)
		fP2S, bP2S, _, _, fps1sP2S, bps1sP2S, fpsAvgP2S, bpsAvgP2S := s.p2s.snapshot(age)
		info := SessionInfo{
			ID:                s.id,
			ServerName:        s.server.name,
			PlayerRemote:      s.playerRemote,
			PlayerPathClass:   ClassifyRemote(s.playerRemote),
			ServerRemote:      s.server.remote,
			ServerPathClass:   ClassifyRemote(s.server.remote),
			WireRemote:        s.wireRemote,
			AgeMs:             age.Milliseconds(),
			FramesS2P:         fS2P,
			BytesS2P:          bS2P,
			FramesP2S:         fP2S,
			BytesP2S:          bP2S,
			MaxFrameBytesS2P:  maxS2P,
			LastFrameBytesS2P: lastS2P,
			FPSAvgS2P:         fpsAvgS2P,
			BytesPerSecAvgS2P: bpsAvgS2P,
			FPSAvgP2S:         fpsAvgP2S,
			BytesPerSecAvgP2S: bpsAvgP2S,
			FPS1sS2P:          fps1sS2P,
			BytesPerSec1sS2P:  bps1sS2P,
			FPS1sP2S:          fps1sP2S,
			BytesPerSec1sP2S:  bps1sP2S,
		}
		if fS2P > 0 {
			info.AvgFrameBytesS2P = bS2P / fS2P
		}
		if s.wireRemote != "" {
			info.WirePathClass = ClassifyRemote(s.wireRemote)
		}
		out = append(out, info)
	}
	return out
}

// HandleServerList handles GET /stream/servers: a JSON list of connected
// streaming servers, for the dashboard's stream panel.
func (r *Relay) HandleServerList(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"servers": r.Servers()})
}

// HandleSessionList handles GET /stream/sessions: live hop telemetry (🎯T96).
func (r *Relay) HandleSessionList(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"sessions": r.Sessions()})
}

// HandleServerSideband handles GET /ws/server?name=<name>: the server's control
// channel. The relay tracks the server and keeps the socket open (draining any
// messages) until it closes.
//
// Same-name re-registration is intentional REPLACE (rebuild-and-run, 🎯T100.1):
// the new process becomes the catalogue entry; the previous sideband is closed
// with reason "replaced" and any live player sessions for that name are
// closed so they cannot linger on the superseded process.
func (r *Relay) HandleServerSideband(w http.ResponseWriter, req *http.Request) {
	name := req.URL.Query().Get("name")
	if name == "" {
		http.Error(w, "name query param required", http.StatusBadRequest)
		return
	}
	c, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	remote := req.RemoteAddr
	ctx, cancel := context.WithCancel(req.Context())
	sc := &serverConn{name: name, sideband: c, remote: remote, cancel: cancel}

	r.mu.Lock()
	old := r.servers[name]
	var sessionsToClose []*session
	if old != nil {
		for id, s := range r.sessions {
			if s.server == old {
				if s.player != nil {
					sessionsToClose = append(sessionsToClose, s)
				}
				// Drop from catalogue immediately so GET /stream/sessions
				// reflects replace before player teardown finishes.
				delete(r.sessions, id)
			}
		}
	}
	r.servers[name] = sc
	r.catalogChangedLocked()
	r.mu.Unlock()

	if old != nil {
		// Close players + old sideband asynchronously: player Close can
		// wait for servePlayer teardown which itself writes player_detached
		// on the old sideband — doing this synchronously deadlocks replace.
		go func(old *serverConn, sessions []*session) {
			for _, s := range sessions {
				s.cancel()
				_ = s.player.CloseNow()
			}
			if old.cancel != nil {
				old.cancel()
			}
			_ = old.sideband.Close(websocket.StatusGoingAway, "replaced")
		}(old, sessionsToClose)
		slog.Info("streamrelay: server replaced",
			"name", name,
			"old_remote", old.remote,
			"new_remote", remote,
			"sessions_evicted", len(sessionsToClose),
			"path_class", ClassifyRemote(remote),
		)
	} else {
		slog.Info("streamrelay: server connected",
			"name", name,
			"remote", remote,
			"path_class", ClassifyRemote(remote),
		)
	}

	// Drain the control socket until it closes (the server sends a hello and
	// otherwise mostly listens). Parse optional orientation from hello JSON
	// (🎯T100.4). ctx is cancelled on same-name replace so the superseded drain exits.
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageText || typ == websocket.MessageBinary {
			o := parseHelloOrientation(data)
			tr := parseHelloTransports(data)
			if o != "" || tr != nil {
				r.mu.Lock()
				if cur := r.servers[name]; cur == sc {
					if o != "" {
						cur.orientation = o
					}
					if tr != nil {
						cur.transports = tr
					}
					r.catalogChangedLocked()
				}
				r.mu.Unlock()
			}
		}
	}
	r.mu.Lock()
	var abandoned []*session
	if r.servers[name] == sc {
		delete(r.servers, name)
		r.catalogChangedLocked()
		for id, s := range r.sessions {
			if s.server == sc {
				delete(r.sessions, id)
				abandoned = append(abandoned, s)
			}
		}
	}
	r.mu.Unlock()
	for _, s := range abandoned {
		s.cancel()
		_ = s.player.CloseNow()
	}
	slog.Info("streamrelay: server disconnected",
		"name", name,
		"remote", remote,
		"path_class", ClassifyRemote(remote),
	)
	_ = c.Close(websocket.StatusNormalClosure, "")
}

// HandleServerWire handles GET /ws/server/wire/<id>: the server dialling in the
// per-session video wire after a player_attached. It's handed to the waiting
// player session.
func (r *Relay) HandleServerWire(w http.ResponseWriter, req *http.Request) {
	id := strings.TrimPrefix(req.URL.Path, "/ws/server/wire/")
	if id == "" || strings.Contains(id, "/") {
		http.Error(w, "session id required", http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	sess := r.sessions[id]
	r.mu.Unlock()
	if sess == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	c, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(maxFrameBytes)
	r.mu.Lock()
	if r.sessions[id] == sess && r.servers[sess.server.name] == sess.server {
		sess.wireRemote = req.RemoteAddr
	} else {
		r.mu.Unlock()
		_ = c.CloseNow()
		return
	}
	r.mu.Unlock()
	slog.Info("streamrelay: wire open",
		"session", id,
		"remote", req.RemoteAddr,
		"path_class", ClassifyRemote(req.RemoteAddr),
	)
	// Hand the wire to the player goroutine and block until the session ends
	// (closing here would tear the wire down).
	select {
	case sess.wireCh <- c:
	case <-sess.done:
		_ = c.CloseNow()
		return
	case <-req.Context().Done():
		_ = c.CloseNow()
		return
	}
	select {
	case <-sess.done:
	case <-req.Context().Done():
	}
	_ = c.CloseNow()
}

// HandlePlayerConnect handles GET /stream/player/<name>: a browser attaching to
// server <name> (the name is the last path segment).
func (r *Relay) HandlePlayerConnect(w http.ResponseWriter, req *http.Request) {
	name := strings.TrimPrefix(req.URL.Path, "/stream/player/")
	if name == "" || strings.Contains(name, "/") {
		http.Error(w, "server name required", http.StatusBadRequest)
		return
	}
	r.servePlayer(w, req, name)
}

// HandlePlayerWire handles GET /ws/wire?preference=<name>&name=<name>: ge's
// NATIVE player (PlayerWireBridge) attaching to server <name>. Same pairing as
// the browser path — the native player just dials a different URL (it was built
// to reach the old broker), so spyder serves it here and repoints are unnecessary.
func (r *Relay) HandlePlayerWire(w http.ResponseWriter, req *http.Request) {
	name := req.URL.Query().Get("preference")
	if name == "" {
		name = req.URL.Query().Get("name")
	}
	if name == "" {
		http.Error(w, "preference or name query param required", http.StatusBadRequest)
		return
	}
	r.servePlayer(w, req, name)
}

// servePlayer pairs a connecting player with server <name>: allocate a session,
// ask the server to open a wire, then pipe frames wire→player and input
// player→wire until either side closes. Shared by the browser and native paths.
func (r *Relay) servePlayer(w http.ResponseWriter, req *http.Request, name string) {
	r.mu.Lock()
	sc := r.servers[name]
	r.mu.Unlock()
	if sc == nil {
		http.Error(w, "no such streaming server", http.StatusNotFound)
		return
	}

	c, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(maxFrameBytes)
	if err := r.AttachPlayer(req.Context(), name, c, req.RemoteAddr); err != nil {
		// The catalogue changed while the WebSocket handshake ran.
		_ = c.CloseNow()
	}
}

// AttachPlayer runs one player session over c against server <name>:
// allocate a session, ask the server to open its wire, then pipe whole
// messages both ways until either side closes or ctx ends. It blocks for
// the session's lifetime and closes c before returning, except when it
// returns ErrNoSuchServer (nothing was started; c is left to the caller).
// playerRemote labels the player in telemetry ("pigeon:<peer>" for a
// pigeon stream, 🎯T93.2).
func (r *Relay) AttachPlayer(parent context.Context, name string, c MsgConn, playerRemote string) error {
	ctx, cancel := context.WithCancel(parent)
	r.mu.Lock()
	sc := r.servers[name]
	if sc == nil {
		r.mu.Unlock()
		cancel()
		return ErrNoSuchServer
	}
	r.seq++
	id := fmt.Sprintf("s%d", r.seq)
	sess := &session{
		id:           id,
		server:       sc,
		player:       c,
		playerRemote: playerRemote,
		wireCh:       make(chan *websocket.Conn, 1),
		cancel:       cancel,
		done:         ctx.Done(),
		started:      time.Now(),
	}
	r.sessions[id] = sess
	r.mu.Unlock()
	slog.Info("streamrelay: player attached",
		"server", name,
		"session", id,
		"player_remote", playerRemote,
		"player_path_class", ClassifyRemote(playerRemote),
		"server_remote", sc.remote,
		"server_path_class", ClassifyRemote(sc.remote),
	)

	defer func() {
		cancel()
		var (
			framesS2P, bytesS2P, maxS2P uint64
			framesP2S, bytesP2S         uint64
			ageMs                       int64
			fpsAvg, bpsAvg              float64
		)
		r.mu.Lock()
		if s := r.sessions[id]; s != nil {
			age := time.Since(s.started)
			ageMs = age.Milliseconds()
			framesS2P, bytesS2P, maxS2P, _, _, _, fpsAvg, bpsAvg = s.s2p.snapshot(age)
			framesP2S, bytesP2S, _, _, _, _, _, _ = s.p2s.snapshot(age)
		}
		delete(r.sessions, id)
		r.mu.Unlock()
		bw := r.ended.add(sess, time.Now()).Relay
		// A dead/replaced sideband does not need a detach (and writing to it
		// with Background could strand cleanup forever).
		r.mu.Lock()
		active := r.servers[name] == sc
		r.mu.Unlock()
		if active {
			writeCtx, stop := context.WithTimeout(context.Background(), time.Second)
			_ = sc.send(writeCtx, map[string]any{"type": "player_detached", "session_id": id})
			stop()
		}
		_ = c.Close(websocket.StatusNormalClosure, "")
		slog.Info("streamrelay: player detached",
			"server", name,
			"session", id,
			"player_remote", playerRemote,
			"player_path_class", ClassifyRemote(playerRemote),
			"frames_s2p", framesS2P,
			"bytes_s2p", bytesS2P,
			"frames_p2s", framesP2S,
			"bytes_p2s", bytesP2S,
			"max_frame_bytes_s2p", maxS2P,
			"fps_avg_s2p", fpsAvg,
			"bytes_per_sec_avg_s2p", bpsAvg,
			"age_ms", ageMs,
			"mbps_s2p_p50", bw.MbpsS2P.P50,
			"mbps_s2p_p90", bw.MbpsS2P.P90,
			"mbps_s2p_max", bw.MbpsS2P.Max,
			"bytes_per_frame_p50", bw.BytesPerFrame.P50,
		)
	}()

	// Ask the server to open the wire for this session.
	sendCtx, stopSend := context.WithTimeout(ctx, wireAttachTimeout)
	err := sc.send(sendCtx, map[string]any{"type": "player_attached", "session_id": id})
	stopSend()
	if err != nil {
		return nil
	}

	// Wait for the server's wire.
	var wire *websocket.Conn
	attachTimer := time.NewTimer(wireAttachTimeout)
	defer attachTimer.Stop()
	select {
	case wire = <-sess.wireCh:
	case <-attachTimer.C:
		slog.Warn("streamrelay: wire attach timed out", "server", name, "session", id)
		return nil
	case <-ctx.Done():
		return nil
	}
	defer wire.Close(websocket.StatusNormalClosure, "")

	// Pipe both directions verbatim. Cancelling pctx when either pipe ends
	// unblocks the other's Read/Write immediately (no close-handshake wait).
	pctx, pcancel := context.WithCancel(ctx)
	defer pcancel()
	sess.startSampling(r.sampleInterval, pctx.Done())
	go func() {
		pipe(pctx, wire, c, sess.noteS2P, id+" s2p")
		pcancel()
	}()
	go func() {
		pipe(pctx, c, wire, sess.noteP2S, id+" p2s")
		pcancel()
	}()
	<-pctx.Done()
	return nil
}

// pipe copies whole WebSocket messages from src to dst verbatim (same message
// type) until either side errors or ctx is cancelled. onMsg is invoked with
// each payload size after a successful write (for 🎯T96 counters).
func pipe(ctx context.Context, src, dst MsgConn, onMsg func(int), tag string) {
	for {
		typ, data, err := src.Read(ctx)
		if err != nil {
			slog.Info("streamrelay: pipe read end", "tag", tag, "error", err)
			return
		}
		if err := dst.Write(ctx, typ, data); err != nil {
			slog.Info("streamrelay: pipe write end",
				"tag", tag, "bytes", len(data), "error", err)
			return
		}
		if onMsg != nil {
			onMsg(len(data))
		}
	}
}
