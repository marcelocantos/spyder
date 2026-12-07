// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/marcelocantos/pigeon"
	"github.com/marcelocantos/pigeon/crypto"
	"github.com/marcelocantos/pigeon/pairing"

	"github.com/marcelocantos/spyder/internal/streamrelay"
)

// ---- in-process pigeon relay (the real relay library on loopback) ----

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	nb := time.Now().Add(-time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		NotBefore:    nb, NotAfter: nb.Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startPigeonRelay serves a raw-QUIC pigeon relay on a random loopback port
// and returns its URL and a client TLS config that trusts it.
func startPigeonRelay(t *testing.T) (string, *tls.Config) {
	t.Helper()
	cert := selfSigned(t)
	srvTLS := &tls.Config{Certificates: []tls.Certificate{cert}}
	wt, err := pigeon.NewWebTransportServer("127.0.0.1:0", srvTLS, pigeon.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := udp.LocalAddr().(*net.UDPAddr).Port
	q := pigeon.NewQUICServer(fmt.Sprintf("127.0.0.1:%d", port), srvTLS, pigeon.Auth{}, wt.Hub())
	go q.ServeWithTLS(udp, srvTLS)
	t.Cleanup(func() { _ = q.Close(); _ = wt.Close() })
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return fmt.Sprintf("https://127.0.0.1:%d", port), &tls.Config{RootCAs: roots}
}

// ---- spyder side: a real streamrelay behind an httptest server ----

func startStreamRelay(t *testing.T) (*streamrelay.Relay, string) {
	t.Helper()
	r := streamrelay.New()
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/server", r.HandleServerSideband)
	mux.HandleFunc("/ws/server/wire/", r.HandleServerWire)
	mux.HandleFunc("/ws/wire", r.HandlePlayerWire)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return r, "ws" + strings.TrimPrefix(srv.URL, "http")
}

// fakeServer is a ge stream server on the loopback relay: it registers
// <name>, opens a wire per player_attached, and hands each wire to onWire.
type fakeServer struct {
	sideband *websocket.Conn
	detached chan string
	cancel   context.CancelFunc
}

func startFakeServer(t *testing.T, base, name, hello string, onWire func(ctx context.Context, wire *websocket.Conn)) *fakeServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sb, _, err := websocket.Dial(ctx, base+"/ws/server?name="+name, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if hello != "" {
		if err := sb.Write(ctx, websocket.MessageText, []byte(hello)); err != nil {
			t.Fatal(err)
		}
	}
	fs := &fakeServer{sideband: sb, detached: make(chan string, 8), cancel: cancel}
	go func() {
		for {
			_, data, err := sb.Read(ctx)
			if err != nil {
				return
			}
			var m struct {
				Type      string `json:"type"`
				SessionID string `json:"session_id"`
			}
			_ = json.Unmarshal(data, &m)
			switch m.Type {
			case "player_attached":
				wire, _, err := websocket.Dial(ctx, base+"/ws/server/wire/"+m.SessionID, nil)
				if err != nil {
					continue
				}
				wire.SetReadLimit(64 << 20)
				go func() { onWire(ctx, wire); _ = wire.CloseNow() }()
			case "player_detached":
				fs.detached <- m.SessionID
			}
		}
	}()
	t.Cleanup(fs.stop)
	return fs
}

func (f *fakeServer) stop() {
	f.cancel()
	_ = f.sideband.CloseNow()
}

// ---- backend + player harness ----

type harness struct {
	relayURL string
	tls      *tls.Config
	sr       *streamrelay.Relay
	wsBase   string
	backend  *Backend
	stateDir string
	lanAddr  string // non-empty ⇒ the backend offers pigeon's LAN path here
	cancel   context.CancelFunc
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	relayURL, clientTLS := startPigeonRelay(t)
	return newHarnessWith(t, relayURL, clientTLS)
}

func newHarnessWith(t *testing.T, relayURL string, clientTLS *tls.Config) *harness {
	t.Helper()
	sr, wsBase := startStreamRelay(t)
	h := &harness{relayURL: relayURL, tls: clientTLS, sr: sr, wsBase: wsBase, stateDir: t.TempDir()}
	h.start(t)
	return h
}

func (h *harness) start(t *testing.T) {
	t.Helper()
	b, err := New(Config{StreamRelay: h.sr, StateDir: h.stateDir, RelayURL: h.relayURL, TLS: h.tls,
		LAN: h.lanAddr != "", LANAddr: h.lanAddr})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	h.backend, h.cancel = b, cancel
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, 10*time.Second, "backend registered", func() bool { return b.Status().Registered })
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type player struct {
	id  crypto.Identity
	rec *crypto.PairingRecord
}

// pair runs the ceremony from the player side against a BeginPairing token
// and returns the player's identity and its stored record.
func (h *harness) pair(t *testing.T, auto bool) (*player, PairingInfo) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	info, err := h.backend.BeginPairing(ctx, BeginPairingArgs{AutoConfirm: auto})
	if err != nil {
		t.Fatal(err)
	}
	if info.Token == "" || info.QR == "" || info.State != PairWaitingForPlayer {
		t.Fatalf("BeginPairing: %+v", info)
	}
	pid, err := crypto.NewFileIdentity(t.TempDir() + "/player.json")
	if err != nil {
		t.Fatal(err)
	}
	cer, err := pairing.Initiate(ctx, &pairing.InitiateArgs{Rendezvous: info.Token, Identity: pid, TLS: h.tls})
	if err != nil {
		t.Fatal(err)
	}
	defer cer.Close()
	playerCode, err := cer.Code(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !auto {
		st, err := h.backend.PairingStatus(ctx, info.ID, PairWaitingForPlayer, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if st.State != PairCode || st.Code != playerCode {
			t.Fatalf("spyder status %+v, player code %s", st, playerCode)
		}
		if _, err := h.backend.ConfirmPairing(info.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := cer.Confirm(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var st PairingInfo
	for st.State != PairPaired {
		st, err = h.backend.PairingStatus(ctx, info.ID, st.State, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if terminal(st.State) && st.State != PairPaired {
			t.Fatalf("pairing ended %+v", st)
		}
	}
	if st.Code != playerCode {
		t.Fatalf("codes differ: spyder %s player %s", st.Code, playerCode)
	}
	return &player{id: pid, rec: rec}, st
}

func (h *harness) connect(t *testing.T, p *player) *pigeon.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, err := pigeon.Connect(ctx, &pigeon.ConnectArgs{Record: p.rec, Identity: p.id, TLS: h.tls})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// ---- tests ----

func TestPairingManualConfirmPersistsAndReconnects(t *testing.T) {
	h := newHarness(t)
	p, st := h.pair(t, false)
	if st.PeerID != crypto.InstanceIDFromPublicKey(p.id.PublicKey()) {
		t.Fatalf("peer id %s", st.PeerID)
	}
	if got := h.backend.Status().Bindings; len(got) != 1 || got[0].PeerID != st.PeerID {
		t.Fatalf("bindings %+v", got)
	}

	// Bindings survive a restart: a fresh backend on the same state dir
	// (same identity) accepts the player without re-pairing.
	h.cancel()
	h.start(t)
	if got := h.backend.Status().Bindings; len(got) != 1 {
		t.Fatalf("bindings after restart %+v", got)
	}
	s := h.connect(t, p)
	waitFor(t, 5*time.Second, "session tracked", func() bool { return h.backend.Connected(st.PeerID) == 1 })

	// Revoke ends the live session and refuses the next connect.
	ok, err := h.backend.Revoke(st.PeerID)
	if err != nil || !ok {
		t.Fatalf("revoke %v %v", ok, err)
	}
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("revoked session still live")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s2, err := pigeon.Connect(ctx, &pigeon.ConnectArgs{Record: p.rec, Identity: p.id, TLS: h.tls}); err == nil {
		// The handshake may complete from the client's view before the
		// backend refuses; the session must not survive.
		select {
		case <-s2.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("revoked player reconnected")
		}
	}
}

func TestPairingAutoConfirm(t *testing.T) {
	h := newHarness(t)
	_, st := h.pair(t, true)
	if st.State != PairPaired || !st.AutoConfirm || len(st.Code) != 6 {
		t.Fatalf("%+v", st)
	}
}

func TestPairingRejectStoresNothing(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	info, err := h.backend.BeginPairing(ctx, BeginPairingArgs{})
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := crypto.NewFileIdentity(t.TempDir() + "/p.json")
	cer, err := pairing.Initiate(ctx, &pairing.InitiateArgs{Rendezvous: info.Token, Identity: pid, TLS: h.tls})
	if err != nil {
		t.Fatal(err)
	}
	defer cer.Close()
	if _, err := cer.Code(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.backend.PairingStatus(ctx, info.ID, PairWaitingForPlayer, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := h.backend.ConfirmPairing(info.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := cer.Confirm(ctx); !errors.Is(err, pairing.ErrRejected) {
		t.Fatalf("player confirm after spyder reject: %v", err)
	}
	st, _ := h.backend.PairingStatus(ctx, info.ID, PairCode, 5*time.Second)
	if st.State != PairRejected {
		t.Fatalf("%+v", st)
	}
	if n := len(h.backend.Status().Bindings); n != 0 {
		t.Fatalf("%d bindings after reject", n)
	}
}

func recvCatalog(t *testing.T, st *pigeon.Stream) CatalogMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := st.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var m CatalogMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	if m.V != CatalogVersion {
		t.Fatalf("catalog version %d", m.V)
	}
	return m
}

func names(m CatalogMessage) string {
	var out []string
	for _, s := range m.Servers {
		out = append(out, s.Name)
	}
	return strings.Join(out, ",")
}

func TestCatalogPushedOnChange(t *testing.T) {
	h := newHarness(t)
	p, _ := h.pair(t, true)
	a := startFakeServer(t, h.wsBase, "alpha", `{"type":"hello","name":"alpha","orientation":"landscape","transports":["cmdstream","h264"]}`, func(context.Context, *websocket.Conn) {})
	waitFor(t, 5*time.Second, "alpha registered", func() bool { return len(h.sr.Catalog()) == 1 && h.sr.Catalog()[0].Orientation != "" })

	s := h.connect(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cat, err := s.OpenStream(ctx, CatalogStream)
	if err != nil {
		t.Fatal(err)
	}
	m := recvCatalog(t, cat)
	if names(m) != "alpha" || m.Servers[0].Orientation != "landscape" || strings.Join(m.Servers[0].Transports, ",") != "cmdstream,h264" {
		t.Fatalf("first catalog %+v", m)
	}

	startFakeServer(t, h.wsBase, "beta", "", func(context.Context, *websocket.Conn) {})
	if m := recvCatalog(t, cat); names(m) != "alpha,beta" || m.Servers[1].Orientation != "" || m.Servers[1].Transports != nil {
		t.Fatalf("after beta %+v", m)
	}
	a.stop()
	if m := recvCatalog(t, cat); names(m) != "beta" {
		t.Fatalf("after alpha left %+v", m)
	}
}

func TestFramingRoundTrip(t *testing.T) {
	for _, size := range []int{0, 1, 7, 8, 9, 100} {
		msg := bytes.Repeat([]byte{0xab}, size)
		var frags [][]byte
		if err := SendFragmented(func(b []byte) error { frags = append(frags, b); return nil }, msg, 8); err != nil {
			t.Fatal(err)
		}
		want := max(1, (size+7)/8)
		if len(frags) != want {
			t.Fatalf("size %d: %d fragments, want %d", size, len(frags), want)
		}
		for i, f := range frags {
			if final := f[0]&FlagFinal != 0; final != (i == len(frags)-1) {
				t.Fatalf("size %d frag %d final=%v", size, i, final)
			}
		}
		i := 0
		got, err := RecvFragmented(context.Background(), func(context.Context) ([]byte, error) { i++; return frags[i-1], nil })
		if err != nil || !bytes.Equal(got, msg) || got == nil {
			t.Fatalf("size %d: %v %d bytes", size, err, len(got))
		}
	}
	if _, err := RecvFragmented(context.Background(), func(context.Context) ([]byte, error) { return nil, nil }); !errors.Is(err, ErrFraming) {
		t.Fatalf("empty fragment: %v", err)
	}
}

func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31) ^ seed
	}
	return b
}

func TestWireBridgeFragmentsLargeMessages(t *testing.T) {
	h := newHarness(t)
	p, _ := h.pair(t, true)

	const up = 3<<20 + 12345 // player → server: 4 fragments
	const down = 2<<20 + 777 // server → player: 3 fragments
	gotUp := make(chan []byte, 1)
	fs := startFakeServer(t, h.wsBase, "maze", "", func(ctx context.Context, wire *websocket.Conn) {
		typ, data, err := wire.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary {
			data = nil
		}
		gotUp <- data
		_ = wire.Write(ctx, websocket.MessageBinary, pattern(down, 0x5a))
		_ = wire.Write(ctx, websocket.MessageBinary, []byte("small"))
		<-ctx.Done()
	})
	waitFor(t, 5*time.Second, "maze registered", func() bool { return len(h.sr.Catalog()) == 1 })

	s := h.connect(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	w, err := s.OpenStream(ctx, WireStreamPrefix+"maze")
	if err != nil {
		t.Fatal(err)
	}
	upMsg := pattern(up, 0x11)
	if err := SendFragmented(w.Send, upMsg, MaxFragmentPayload); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-gotUp:
		if !bytes.Equal(got, upMsg) {
			t.Fatalf("server got %d bytes, want %d intact", len(got), len(upMsg))
		}
	case <-ctx.Done():
		t.Fatal("server never received the wire message")
	}

	// Count raw fragments to prove the large message was split.
	frags := 0
	countingRecv := func(ctx context.Context) ([]byte, error) { frags++; return w.Recv(ctx) }
	gotDown, err := RecvFragmented(ctx, countingRecv)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotDown, pattern(down, 0x5a)) {
		t.Fatalf("player got %d bytes, want %d intact", len(gotDown), down)
	}
	if frags != 3 {
		t.Fatalf("%d fragments for %d bytes, want 3", frags, down)
	}
	if small, err := RecvFragmented(ctx, w.Recv); err != nil || string(small) != "small" {
		t.Fatalf("second message %q %v", small, err)
	}

	sessions := h.sr.Sessions()
	if len(sessions) != 1 || sessions[0].PlayerPathClass != streamrelay.PathPigeon {
		t.Fatalf("relay sessions %+v", sessions)
	}

	// The player closing its wire detaches it from the server.
	_ = w.CloseWrite()
	select {
	case <-fs.detached:
	case <-ctx.Done():
		t.Fatal("no player_detached after the player closed its wire")
	}
	// ... and spyder closes its side: the player reads EOF.
	if _, err := w.Recv(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("after detach: %v", err)
	}
}

func TestWireServerGoneClosesPlayerStream(t *testing.T) {
	h := newHarness(t)
	p, _ := h.pair(t, true)
	fs := startFakeServer(t, h.wsBase, "tilt", "", func(ctx context.Context, wire *websocket.Conn) {
		_ = wire.Write(ctx, websocket.MessageBinary, []byte("hi"))
		<-ctx.Done()
	})
	waitFor(t, 5*time.Second, "tilt registered", func() bool { return len(h.sr.Catalog()) == 1 })
	s := h.connect(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w, err := s.OpenStream(ctx, WireStreamPrefix+"tilt")
	if err != nil {
		t.Fatal(err)
	}
	if m, err := RecvFragmented(ctx, w.Recv); err != nil || string(m) != "hi" {
		t.Fatalf("%q %v", m, err)
	}
	fs.stop() // the game server exits
	if _, err := w.Recv(ctx); err == nil {
		t.Fatal("player wire still open after the server left")
	}
	waitFor(t, 5*time.Second, "relay session gone", func() bool { return len(h.sr.Sessions()) == 0 })
}

func TestWireForUnknownServerIsRefused(t *testing.T) {
	h := newHarness(t)
	p, _ := h.pair(t, true)
	s := h.connect(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w, err := s.OpenStream(ctx, WireStreamPrefix+"nope")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Send([]byte{FlagFinal}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recv(ctx); err == nil {
		t.Fatal("wire to an unregistered server was not refused")
	}
}

func TestDisabledBackend(t *testing.T) {
	sr := streamrelay.New()
	b, err := New(Config{StreamRelay: sr, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.BeginPairing(context.Background(), BeginPairingArgs{}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	cancel()
	<-done
}

func TestUnreachableRelayDoesNotFail(t *testing.T) {
	savedMin, savedSlow := registerBackoffMin, registerSlow
	registerBackoffMin, registerSlow = 50*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { registerBackoffMin, registerSlow = savedMin, savedSlow })
	b, err := New(Config{StreamRelay: streamrelay.New(), StateDir: t.TempDir(), RelayURL: "https://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	waitFor(t, 15*time.Second, "registration error recorded", func() bool { return b.Status().LastError != "" })
	if b.Status().Registered {
		t.Fatal("registered against a dead relay")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}
