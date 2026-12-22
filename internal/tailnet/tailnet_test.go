// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tailnet

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const selfJSON = `{"BackendState":"Running","Self":{"UserID":7,"DNSName":"mac.example.ts.net.","TailscaleIPs":["100.100.1.1","fd7a:115c:a1e0::1"]},"User":{"7":{"ID":7,"LoginName":"owner@example.com"}}}`

func stub(status string, whois map[string]string) Run {
	return func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "status":
			return []byte(status), nil
		case "whois":
			if out, ok := whois[args[2]]; ok {
				return []byte(out), nil
			}
			return nil, errors.New("no such peer")
		}
		return nil, errors.New("unexpected")
	}
}

func TestAuthorizeOwnUntaggedNodesOnly(t *testing.T) {
	c := New(stub(selfJSON, map[string]string{
		"100.80.0.1": `{"Node":{"Name":"phone.example.ts.net.","User":7},"UserProfile":{"ID":7,"LoginName":"owner@example.com"}}`,
		"100.80.0.2": `{"Node":{"Name":"guest.example.ts.net.","User":9},"UserProfile":{"ID":9,"LoginName":"guest@example.com"}}`,
		"100.80.0.3": `{"Node":{"Name":"tagged.example.ts.net.","User":0}}`,
		// Real tagged nodes carry a non-zero synthetic user.
		"100.80.0.5": `{"Node":{"Name":"ci.example.ts.net.","User":7,"Tags":["tag:ci"]},"UserProfile":{"ID":7,"LoginName":"tagged-devices"}}`,
		"100.80.0.6": `{"Node":{"Name":"shared.example.ts.net.","User":7,"Sharer":9},"UserProfile":{"ID":7,"LoginName":"owner@example.com"}}`,
		"100.80.0.7": `{"Node":{"Name":"other.example.ts.net.","User":7},"UserProfile":{"ID":7,"LoginName":"tagged-devices"}}`,
		// An owner node whose name is only the root would key as "tailnet:".
		"100.80.0.8": `{"Node":{"Name":".","User":7},"UserProfile":{"ID":7,"LoginName":"owner@example.com"}}`,
	}))
	ctx := context.Background()
	p, err := c.Authorize(ctx, netip.MustParseAddr("100.80.0.1"))
	if err != nil || p.Name != "phone.example.ts.net" {
		t.Fatalf("owner node: %+v %v", p, err)
	}
	for _, ip := range []string{"100.80.0.2", "100.80.0.3", "100.80.0.4", "100.80.0.5", "100.80.0.6", "100.80.0.7", "100.80.0.8"} {
		if _, err := c.Authorize(ctx, netip.MustParseAddr(ip)); err == nil {
			t.Errorf("%s admitted", ip)
		}
	}
}

// A tagged Mac shares the synthetic tagged-devices user with every tagged
// node: nothing may be admitted.
func TestTaggedSelfAdmitsNothing(t *testing.T) {
	for _, status := range []string{
		`{"BackendState":"Running","Self":{"UserID":5,"DNSName":"mac.","TailscaleIPs":["100.100.1.1"],"Tags":["tag:lab"]}}`,
		`{"BackendState":"Running","Self":{"UserID":5,"DNSName":"mac.","TailscaleIPs":["100.100.1.1"]},"User":{"5":{"ID":5,"LoginName":"tagged-devices"}}}`,
	} {
		c := New(stub(status, map[string]string{
			"100.80.0.5": `{"Node":{"Name":"ci.","User":5,"Tags":["tag:ci"]},"UserProfile":{"ID":5,"LoginName":"tagged-devices"}}`,
			"100.80.0.6": `{"Node":{"Name":"ci2.","User":5},"UserProfile":{"ID":5,"LoginName":"tagged-devices"}}`,
		}))
		for _, ip := range []string{"100.80.0.5", "100.80.0.6"} {
			if _, err := c.Authorize(context.Background(), netip.MustParseAddr(ip)); !errors.Is(err, ErrSelfTagged) {
				t.Errorf("%s: %v, want ErrSelfTagged", ip, err)
			}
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
	c := New(stub(selfJSON, nil))
	s, err := c.Self(context.Background())
	if err != nil || s.DNSName != "mac.example.ts.net" || s.UserID != 7 || s.Login != "owner@example.com" || len(s.IPs) != 2 {
		t.Fatalf("%+v %v", s, err)
	}
	if mine, err := c.IsSelfAddr(context.Background(), netip.MustParseAddr("fd7a:115c:a1e0::1")); !mine || err != nil {
		t.Fatalf("IsSelfAddr v6: %v %v", mine, err)
	}
	if mine, _ := c.IsSelfAddr(context.Background(), netip.MustParseAddr("100.100.1.2")); mine {
		t.Fatal("another address counted as self")
	}
}

// Self is re-read after its TTL, and an answer without addresses is never
// cached.
func TestSelfRefreshesAndNeverCachesEmpty(t *testing.T) {
	var mu sync.Mutex
	status := `{"BackendState":"Running","Self":{"UserID":7,"DNSName":"mac.","TailscaleIPs":[]}}`
	runs := 0
	c := New(func(_ context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		runs++
		return []byte(status), nil
	})
	now := time.Unix(1000, 0)
	c.nowFor = func() time.Time { return now }
	if _, err := c.Self(context.Background()); err == nil {
		t.Fatal("empty addresses accepted")
	}
	mu.Lock()
	status = selfJSON
	mu.Unlock()
	if s, err := c.Self(context.Background()); err != nil || len(s.IPs) != 2 {
		t.Fatalf("after addresses appeared: %+v %v", s, err)
	}
	mu.Lock()
	status = `{"BackendState":"Running","Self":{"UserID":7,"DNSName":"mac.","TailscaleIPs":["100.100.9.9"]}}`
	mu.Unlock()
	if s, _ := c.Self(context.Background()); len(s.IPs) != 2 {
		t.Fatal("cache not used inside TTL")
	}
	now = now.Add(selfTTL)
	if s, _ := c.Self(context.Background()); len(s.IPs) != 1 || s.IPs[0] != netip.MustParseAddr("100.100.9.9") {
		t.Fatalf("not refreshed after TTL: %+v", s)
	}
}

// A whois error is not remembered; concurrent lookups share one CLI run.
func TestWhoisErrorsNotCachedAndLookupsCollapse(t *testing.T) {
	var runs atomic.Int32
	fail := atomic.Bool{}
	fail.Store(true)
	gate := make(chan struct{})
	c := New(func(_ context.Context, args ...string) ([]byte, error) {
		runs.Add(1)
		if fail.Load() {
			return nil, errors.New("tailscaled restarting")
		}
		<-gate
		return []byte(`{"Node":{"Name":"phone.","User":7}}`), nil
	})
	addr := netip.MustParseAddr("100.80.0.1")
	if _, err := c.Whois(context.Background(), addr); err == nil {
		t.Fatal("error swallowed")
	}
	fail.Store(false)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Whois(context.Background(), addr); err != nil {
				t.Error(err)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()
	if n := runs.Load(); n != 2 {
		t.Fatalf("%d CLI runs, want 2 (one failure, one shared lookup)", n)
	}
}

func TestWhoisCacheEvicts(t *testing.T) {
	c := New(func(_ context.Context, args ...string) ([]byte, error) {
		return []byte(`{"Node":{"Name":"n.","User":7}}`), nil
	})
	now := time.Unix(1000, 0)
	c.nowFor = func() time.Time { return now }
	for i := range maxWhoisCache + 10 {
		a := netip.AddrFrom4([4]byte{100, 64, byte(i >> 8), byte(i)})
		if _, err := c.Whois(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(c.whois); n > maxWhoisCache {
		t.Fatalf("cache holds %d", n)
	}
	now = now.Add(whoisTTL)
	_, _ = c.Whois(context.Background(), netip.MustParseAddr("100.99.0.1"))
	if n := len(c.whois); n != 1 {
		t.Fatalf("expired entries kept: %d", n)
	}
}
