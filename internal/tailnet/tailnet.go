// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package tailnet asks the local Tailscale client who this machine is and
// who a peer address belongs to. It shells out to the `tailscale` CLI, which
// talks to tailscaled's LocalAPI as the current user; spyder holds no
// Tailscale credentials of its own.
package tailnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Self is this machine's node on the tailnet.
type Self struct {
	UserID  int64
	DNSName string // MagicDNS name without the trailing dot
	IPs     []netip.Addr
}

// Peer is the node that owns a tailnet address.
type Peer struct {
	UserID int64
	Name   string // MagicDNS name without the trailing dot
}

// Run executes the tailscale CLI; tests substitute it.
type Run func(ctx context.Context, args ...string) ([]byte, error)

// CLI runs the installed tailscale binary.
func CLI(ctx context.Context, args ...string) ([]byte, error) {
	bin, err := exec.LookPath("tailscale")
	if err != nil {
		bin = "/usr/local/bin/tailscale"
	}
	return exec.CommandContext(ctx, bin, args...).Output()
}

// Client caches the self lookup; whois answers are cached briefly so a
// reconnect storm does not fork one CLI per connection.
type Client struct {
	Run Run

	mu     sync.Mutex
	self   *Self
	whois  map[netip.Addr]cached
	ttl    time.Duration
	nowFor func() time.Time
}

type cached struct {
	peer Peer
	err  error
	at   time.Time
}

// New returns a Client over run (CLI when nil).
func New(run Run) *Client {
	if run == nil {
		run = CLI
	}
	return &Client{Run: run, whois: map[netip.Addr]cached{}, ttl: time.Minute, nowFor: time.Now}
}

// Self reports this node. A failure is not cached: tailscaled may come up later.
func (c *Client) Self(ctx context.Context) (Self, error) {
	c.mu.Lock()
	if c.self != nil {
		s := *c.self
		c.mu.Unlock()
		return s, nil
	}
	c.mu.Unlock()
	out, err := c.Run(ctx, "status", "--json", "--peers=false")
	if err != nil {
		return Self{}, fmt.Errorf("tailscale status: %w", err)
	}
	var st struct {
		BackendState string
		Self         struct {
			UserID       int64
			DNSName      string
			TailscaleIPs []string
		}
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return Self{}, fmt.Errorf("tailscale status: %w", err)
	}
	if st.BackendState != "Running" || st.Self.UserID == 0 {
		return Self{}, fmt.Errorf("tailscale is not running (state %q)", st.BackendState)
	}
	s := Self{UserID: st.Self.UserID, DNSName: strings.TrimSuffix(st.Self.DNSName, ".")}
	for _, ip := range st.Self.TailscaleIPs {
		if a, err := netip.ParseAddr(ip); err == nil {
			s.IPs = append(s.IPs, a)
		}
	}
	c.mu.Lock()
	c.self = &s
	c.mu.Unlock()
	return s, nil
}

// Whois names the node that owns addr.
func (c *Client) Whois(ctx context.Context, addr netip.Addr) (Peer, error) {
	addr = addr.Unmap()
	c.mu.Lock()
	if hit, ok := c.whois[addr]; ok && c.nowFor().Sub(hit.at) < c.ttl {
		c.mu.Unlock()
		return hit.peer, hit.err
	}
	c.mu.Unlock()
	p, err := c.whoisUncached(ctx, addr)
	c.mu.Lock()
	c.whois[addr] = cached{peer: p, err: err, at: c.nowFor()}
	c.mu.Unlock()
	return p, err
}

func (c *Client) whoisUncached(ctx context.Context, addr netip.Addr) (Peer, error) {
	out, err := c.Run(ctx, "whois", "--json", addr.String())
	if err != nil {
		return Peer{}, fmt.Errorf("tailscale whois %s: %w", addr, err)
	}
	var w struct {
		Node struct {
			Name string
			User int64
		}
		UserProfile struct {
			ID int64
		}
	}
	if err := json.Unmarshal(out, &w); err != nil {
		return Peer{}, fmt.Errorf("tailscale whois %s: %w", addr, err)
	}
	if w.Node.Name == "" {
		return Peer{}, fmt.Errorf("tailscale whois %s: no node", addr)
	}
	return Peer{UserID: w.Node.User, Name: strings.TrimSuffix(w.Node.Name, ".")}, nil
}

// IsTailnetAddr reports whether addr is in Tailscale's address ranges.
func IsTailnetAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return cgnat.Contains(addr) || ula.Contains(addr)
}

var (
	cgnat = netip.MustParsePrefix("100.64.0.0/10")
	ula   = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// ErrNotOwner is returned when a tailnet peer belongs to another user.
var ErrNotOwner = errors.New("tailnet peer belongs to another user")

// Authorize accepts a tailnet address only when its node belongs to the
// same Tailscale user as this machine. Shared-in nodes and tagged nodes
// (no user of their own) are refused.
func (c *Client) Authorize(ctx context.Context, addr netip.Addr) (Peer, error) {
	self, err := c.Self(ctx)
	if err != nil {
		return Peer{}, err
	}
	p, err := c.Whois(ctx, addr)
	if err != nil {
		return Peer{}, err
	}
	if p.UserID == 0 || p.UserID != self.UserID {
		return p, fmt.Errorf("%w: %s", ErrNotOwner, p.Name)
	}
	return p, nil
}
