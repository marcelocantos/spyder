// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The same rule holds the address a checks file names, the first request for
// it and every redirect from it.
func TestAWebProbeAsksOnlyForPublicPages(t *testing.T) {
	sent := 0
	m := &machine{client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		sent++
		return nil, context.Canceled
	})}}
	for _, address := range []string{
		"http://example.com/",
		"https://localhost/", "https://LocalHost/", "https://localhost./", "https://a.localhost/",
		"https://printer.local/", "https://Printer.LOCAL./",
		"https://127.0.0.1/", "https://127.0.0.1./", "https://[::1]/", "https://[::ffff:127.0.0.1]/",
		"https://0.0.0.0/", "https://[::]/",
		"https://10.0.0.1/", "https://172.16.0.1/", "https://192.168.1.1./", "https://[fd7a:115c:a1e0::1]/",
		"https://169.254.169.254/", "https://[fe80::1%25en0]/", "https://[ff02::1]/", "https://224.0.0.1/",
		"https://100.64.0.1/", "https://100.127.255.254/", "https://[64:ff9b::7f00:1]/",
		"https:///nohost",
	} {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		if publicPage(u) == nil {
			t.Errorf("%s is let through", address)
		}
		if _, err := parseProbe("web " + address); err == nil && strings.HasPrefix(address, "https://") {
			t.Errorf("a checks file may name %s", address)
		}
		if _, err := m.readPage(context.Background(), address); err == nil || sent != 0 {
			t.Errorf("%s is asked for: %v", address, err)
			sent = 0
		}
		if publicRedirect(&http.Request{URL: u}, nil) == nil {
			t.Errorf("a redirect to %s is followed", address)
		}
	}
	for _, address := range []string{
		"https://example.com/a", "https://EXAMPLE.com./", "https://notlocalhost.example/", "https://93.184.216.34/",
		"https://100.63.255.254/", "https://100.128.0.1/", "https://[2606:4700::1111]/", "https://[64:ff9b::5db8:d822]/",
	} {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		if err := publicPage(u); err != nil {
			t.Errorf("%s: %v", address, err)
		}
		if _, err := parseProbe("web " + address); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
}

// A name says nothing about where it leads: the connection is held to the
// address it resolved to, whatever was asked for.
func TestANameThatLeadsHereIsNotConnectedTo(t *testing.T) {
	var reached atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer server.Close()
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Past the check on the name, straight to the client.
	resp, err := pageClient().Get("https://localhost:" + u.Port() + "/")
	if err == nil {
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "is not a public address") || reached.Load() != 0 {
		t.Errorf("localhost was connected to: %v (%d requests)", err, reached.Load())
	}
	for address, public := range map[string]bool{
		"192.168.1.4:443": false, "[fe80::1%en0]:443": false, "100.100.100.100:443": false, "[::1]:443": false,
		"93.184.216.34:443": true, "[2606:4700::1111]:443": true,
	} {
		if err := publicOnly("tcp", address, nil); (err == nil) != public {
			t.Errorf("%s: %v", address, err)
		}
	}
	if pageTransport.Proxy != nil {
		t.Error("a proxy would resolve names where the dialer cannot see")
	}
}
