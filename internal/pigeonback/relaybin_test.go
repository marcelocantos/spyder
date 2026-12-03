// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// relayBinEnv names a built pigeon relay binary (`go build ./cmd/pigeon` in
// a pigeon checkout). Unset ⇒ the test skips.
const relayBinEnv = "SPYDER_PIGEON_RELAY_BIN"

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).Port
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// TestAgainstRelayBinary runs pairing, the catalogue and a fragmented wire
// through the real pigeon relay process (raw QUIC, self-signed certificate
// trusted via --cert-out), not the in-process relay library.
func TestAgainstRelayBinary(t *testing.T) {
	bin := os.Getenv(relayBinEnv)
	if bin == "" {
		t.Skipf("%s not set (go build ./cmd/pigeon in a pigeon checkout)", relayBinEnv)
	}
	dir := t.TempDir()
	quicPort, httpPort := freePort(t, "udp"), freePort(t, "tcp")
	certPath := filepath.Join(dir, "relay.pem")
	cmd := exec.Command(bin, "-port", fmt.Sprint(httpPort), "-quic-port", fmt.Sprint(quicPort), "-cert-out", certPath)
	cmd.Env = append(os.Environ(), "PIGEON_TOKEN=")
	var logBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logBuf, &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("relay log:\n%s", logBuf.String())
		}
	})
	waitFor(t, 20*time.Second, "relay certificate", func() bool {
		st, err := os.Stat(certPath)
		return err == nil && st.Size() > 0
	})
	pem, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("relay wrote an unparsable certificate")
	}
	h := newHarnessWith(t, fmt.Sprintf("https://127.0.0.1:%d", quicPort), &tls.Config{RootCAs: roots})

	p, st := h.pair(t, true)
	t.Logf("paired player %s via relay binary (code %s)", st.PeerID, st.Code)

	const down = 1<<20 + 4096 // > one pigeon record
	startFakeServer(t, h.wsBase, "jevons", `{"type":"hello","name":"jevons","orientation":"portrait"}`, func(ctx context.Context, wire *websocket.Conn) {
		if _, data, err := wire.Read(ctx); err == nil {
			_ = wire.Write(ctx, websocket.MessageBinary, append(pattern(down, 0x33), data...))
		}
		<-ctx.Done()
	})
	waitFor(t, 5*time.Second, "server registered", func() bool { return len(h.sr.Catalog()) == 1 && h.sr.Catalog()[0].Orientation != "" })

	s := h.connect(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cat, err := s.OpenStream(ctx, CatalogStream)
	if err != nil {
		t.Fatal(err)
	}
	if m := recvCatalog(t, cat); names(m) != "jevons" || m.Servers[0].Orientation != "portrait" {
		t.Fatalf("catalog %+v", m)
	}
	w, err := s.OpenStream(ctx, WireStreamPrefix+"jevons")
	if err != nil {
		t.Fatal(err)
	}
	if err := SendFragmented(w.Send, []byte("ping"), 0); err != nil {
		t.Fatal(err)
	}
	frags := 0
	got, err := RecvFragmented(ctx, func(ctx context.Context) ([]byte, error) { frags++; return w.Recv(ctx) })
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, append(pattern(down, 0x33), "ping"...)) || frags != 2 {
		t.Fatalf("got %d bytes in %d fragments", len(got), frags)
	}
}
