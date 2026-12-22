// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tailnet

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func stub(whois map[string]string) Run {
	return func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "status":
			return []byte(`{"BackendState":"Running","Self":{"UserID":7,"DNSName":"mac.example.ts.net.","TailscaleIPs":["100.100.1.1"]}}`), nil
		case "whois":
			if out, ok := whois[args[2]]; ok {
				return []byte(out), nil
			}
			return nil, errors.New("no such peer")
		}
		return nil, errors.New("unexpected")
	}
}

func TestAuthorizeSameUserOnly(t *testing.T) {
	c := New(stub(map[string]string{
		"100.80.0.1": `{"Node":{"Name":"phone.example.ts.net.","User":7}}`,
		"100.80.0.2": `{"Node":{"Name":"guest.example.ts.net.","User":9}}`,
		"100.80.0.3": `{"Node":{"Name":"tagged.example.ts.net.","User":0}}`,
	}))
	ctx := context.Background()
	p, err := c.Authorize(ctx, netip.MustParseAddr("100.80.0.1"))
	if err != nil || p.Name != "phone.example.ts.net" {
		t.Fatalf("owner node: %+v %v", p, err)
	}
	for _, ip := range []string{"100.80.0.2", "100.80.0.3", "100.80.0.4"} {
		if _, err := c.Authorize(ctx, netip.MustParseAddr(ip)); err == nil {
			t.Fatalf("%s admitted", ip)
		}
	}
}

func TestIsTailnetAddr(t *testing.T) {
	for ip, want := range map[string]bool{
		"100.64.0.1": true, "100.127.255.254": true, "100.128.0.1": false,
		"192.168.1.10": false, "fd7a:115c:a1e0::1": true, "::ffff:100.80.0.1": true,
	} {
		if got := IsTailnetAddr(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
}

func TestSelf(t *testing.T) {
	s, err := New(stub(nil)).Self(context.Background())
	if err != nil || s.DNSName != "mac.example.ts.net" || s.UserID != 7 || len(s.IPs) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
}
