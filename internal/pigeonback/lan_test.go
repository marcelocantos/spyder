// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/marcelocantos/pigeon"

	"github.com/marcelocantos/spyder/internal/pigeonback/pigeontest"
)

// TestLANPathCarriesCatalogAndWire: a bound player that prefers the LAN
// path moves its session onto spyder's direct LAN listener (pigeon's LAN
// upgrade, offered over the relay session), and the catalogue and a wire
// then run over the direct connection.
func TestLANPathCarriesCatalogAndWire(t *testing.T) {
	relayURL, clientTLS := pigeontest.StartRelay(t)
	sr, wsBase := startStreamRelay(t)
	h := &harness{relayURL: relayURL, tls: clientTLS, sr: sr, wsBase: wsBase,
		stateDir: t.TempDir(), lanAddr: "127.0.0.1:0"}
	h.start(t)
	lan := h.backend.Status().LANAddr
	if !strings.HasPrefix(lan, "127.0.0.1:") {
		t.Fatalf("LAN listener at %q, want 127.0.0.1:<port>", lan)
	}
	p, _ := h.pair(t, true)
	startFakeServer(t, wsBase, "lanmaze", "", func(ctx context.Context, wire *websocket.Conn) {
		if _, data, err := wire.Read(ctx); err == nil {
			_ = wire.Write(ctx, websocket.MessageBinary, append([]byte("echo:"), data...))
		}
		<-ctx.Done()
	})
	waitFor(t, 5*time.Second, "server registered", func() bool { return len(sr.Catalog()) == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := pigeon.Connect(ctx, &pigeon.ConnectArgs{Record: p.rec, Identity: p.id, TLS: h.tls, PreferLAN: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	select {
	case <-s.LANReady():
	case <-ctx.Done():
		t.Fatal("no LAN upgrade")
	}
	if !s.UsingLAN() {
		t.Fatal("session did not move to the LAN path")
	}

	cat, err := s.OpenStream(ctx, CatalogStream)
	if err != nil {
		t.Fatal(err)
	}
	if m := recvCatalog(t, cat); names(m) != "lanmaze" {
		t.Fatalf("catalog over LAN %+v", m)
	}
	w, err := s.OpenStream(ctx, WireStreamPrefix+"lanmaze")
	if err != nil {
		t.Fatal(err)
	}
	if err := SendFragmented(w.Send, []byte("ping"), 0); err != nil {
		t.Fatal(err)
	}
	got, err := RecvFragmented(ctx, w.Recv)
	if err != nil || !bytes.Equal(got, []byte("echo:ping")) {
		t.Fatalf("wire over LAN: %q %v", got, err)
	}
}
