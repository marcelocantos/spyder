// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package pigeontest runs the real pigeon relay library on loopback for
// tests. Nothing here reaches the public relay.
package pigeontest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/marcelocantos/pigeon"
)

// StartRelay serves a raw-QUIC pigeon relay on a random loopback port, with
// a fresh self-signed certificate, until the test ends. It returns the
// relay's URL and a client TLS config that trusts it.
func StartRelay(t testing.TB) (string, *tls.Config) {
	t.Helper()
	return StartRelayAuth(t, pigeon.Auth{})
}

// StartRelayAuth is StartRelay with the relay's admission rules set, as
// the public relay's are when it has a registration token
// (pigeon.BearerTokenAuth).
func StartRelayAuth(t testing.TB, auth pigeon.Auth) (string, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	notBefore := time.Now().Add(-time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		NotBefore:    notBefore, NotAfter: notBefore.Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	srvTLS := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}

	wt, err := pigeon.NewWebTransportServer("127.0.0.1:0", srvTLS, auth)
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := udp.LocalAddr().(*net.UDPAddr).Port
	q := pigeon.NewQUICServer(fmt.Sprintf("127.0.0.1:%d", port), srvTLS, auth, wt.Hub())
	go q.ServeWithTLS(udp, srvTLS)
	t.Cleanup(func() { _ = q.Close(); _ = wt.Close() })

	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return fmt.Sprintf("https://127.0.0.1:%d", port), &tls.Config{RootCAs: roots}
}
