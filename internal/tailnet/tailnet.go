// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package tailnet asks the local Tailscale client who this machine is and
// who a peer address belongs to. It shells out to the `tailscale` CLI, which
// talks to tailscaled's LocalAPI as the current user; spyder holds no
// Tailscale credentials of its own.
//
// Trust rule: a peer is the owner's own device only when both this machine
// and the peer are untagged nodes of the same Tailscale user and the peer
// is not shared in. Tagged nodes all carry one synthetic "tagged-devices"
// user, so a user-id comparison alone would admit every tagged node on the
// tailnet whenever this machine is itself tagged.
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

	"golang.org/x/sync/singleflight"
)

// TaggedDevicesLogin is the login name Tailscale gives the synthetic user
// that owns every tagged node.
const TaggedDevicesLogin = "tagged-devices"

// Self is this machine's node on the tailnet.
type Self struct {
	UserID  int64
	Login   string
	DNSName string // MagicDNS name without the trailing dot
	IPs     []netip.Addr
	Tags    []string
}

// Peer is the node that owns a tailnet address.
type Peer struct {
	UserID int64
	Login  string
	Name   string // MagicDNS name without the trailing dot
	Tags   []string
	Sharer int64 // non-zero when the node is shared in from another tailnet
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

// Cache bounds. Successful answers only are cached: an error (tailscaled
// restarting, a CLI timeout) is retried on the next connection, never
// remembered as a refusal.
const (
	selfTTL       = 30 * time.Second
	whoisTTL      = time.Minute
	maxWhoisCache = 1024
)

// Client caches the self lookup and whois answers briefly, and collapses
// concurrent lookups of one address into one CLI run, so a reconnect storm
// does not fork one CLI per connection.
type Client struct {
	Run Run

	mu     sync.Mutex
	self   *Self
	selfAt time.Time
	whois  map[netip.Addr]cached
	nowFor func() time.Time
	group  singleflight.Group
}

type cached struct {
	peer Peer
	at   time.Time
}

// New returns a Client over run (CLI when nil).
func New(run Run) *Client {
	if run == nil {
		run = CLI
	}
	return &Client{Run: run, whois: map[netip.Addr]cached{}, nowFor: time.Now}
}

// Self reports this node. Answers are cached for selfTTL so a change of
// account, tags or addresses is seen within that time; a failure or an
// answer with no addresses is never cached.
func (c *Client) Self(ctx context.Context) (Self, error) {
	c.mu.Lock()
	if c.self != nil && c.nowFor().Sub(c.selfAt) < selfTTL {
		s := *c.self
		c.mu.Unlock()
		return s, nil
	}
	c.mu.Unlock()
	v, err, _ := c.group.Do("self", func() (any, error) { return c.selfUncached(ctx) })
	if err != nil {
		return Self{}, err
	}
	return v.(Self), nil
}

func (c *Client) selfUncached(ctx context.Context) (Self, error) {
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
			Tags         []string
		}
		User map[string]struct {
			ID        int64
			LoginName string
		}
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return Self{}, fmt.Errorf("tailscale status: %w", err)
	}
	if st.BackendState != "Running" || st.Self.UserID == 0 {
		return Self{}, fmt.Errorf("tailscale is not running (state %q)", st.BackendState)
	}
	s := Self{UserID: st.Self.UserID, DNSName: strings.TrimSuffix(st.Self.DNSName, "."), Tags: st.Self.Tags}
	for _, u := range st.User {
		if u.ID == st.Self.UserID {
			s.Login = u.LoginName
		}
	}
	for _, ip := range st.Self.TailscaleIPs {
		if a, err := netip.ParseAddr(ip); err == nil {
			s.IPs = append(s.IPs, a.Unmap())
		}
	}
	if len(s.IPs) == 0 {
		return Self{}, errors.New("tailscale is running but this node has no addresses yet")
	}
	c.mu.Lock()
	c.self, c.selfAt = &s, c.nowFor()
	c.mu.Unlock()
	return s, nil
}

// Whois names the node that owns addr.
func (c *Client) Whois(ctx context.Context, addr netip.Addr) (Peer, error) {
	addr = addr.Unmap()
	now := c.nowFor()
	c.mu.Lock()
	if hit, ok := c.whois[addr]; ok && now.Sub(hit.at) < whoisTTL {
		c.mu.Unlock()
		return hit.peer, nil
	}
	c.mu.Unlock()
	v, err, _ := c.group.Do("whois "+addr.String(), func() (any, error) {
		p, err := c.whoisUncached(ctx, addr)
		if err != nil {
			return Peer{}, err
		}
		c.mu.Lock()
		c.storeLocked(addr, p)
		c.mu.Unlock()
		return p, nil
	})
	if err != nil {
		return Peer{}, err
	}
	return v.(Peer), nil
}

// storeLocked caches p, evicting expired entries first and refusing to grow
// past maxWhoisCache (the oldest entry goes).
func (c *Client) storeLocked(addr netip.Addr, p Peer) {
	now := c.nowFor()
	for a, hit := range c.whois {
		if now.Sub(hit.at) >= whoisTTL {
			delete(c.whois, a)
		}
	}
	if len(c.whois) >= maxWhoisCache {
		var oldest netip.Addr
		var oldestAt time.Time
		for a, hit := range c.whois {
			if oldestAt.IsZero() || hit.at.Before(oldestAt) {
				oldest, oldestAt = a, hit.at
			}
		}
		delete(c.whois, oldest)
	}
	c.whois[addr] = cached{peer: p, at: now}
}

func (c *Client) whoisUncached(ctx context.Context, addr netip.Addr) (Peer, error) {
	out, err := c.Run(ctx, "whois", "--json", addr.String())
	if err != nil {
		return Peer{}, fmt.Errorf("tailscale whois %s: %w", addr, err)
	}
	var w struct {
		Node struct {
			Name   string
			User   int64
			Tags   []string
			Sharer int64
		}
		UserProfile struct {
			ID        int64
			LoginName string
		}
	}
	if err := json.Unmarshal(out, &w); err != nil {
		return Peer{}, fmt.Errorf("tailscale whois %s: %w", addr, err)
	}
	// The name keys the peer's sessions: a bare "." would leave it empty.
	name := strings.TrimSuffix(w.Node.Name, ".")
	if name == "" {
		return Peer{}, fmt.Errorf("tailscale whois %s: no node name", addr)
	}
	return Peer{
		UserID: w.Node.User,
		Login:  w.UserProfile.LoginName,
		Name:   name,
		Tags:   w.Node.Tags,
		Sharer: w.Node.Sharer,
	}, nil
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

// ErrNotOwner is returned when a tailnet peer is not one of this user's own
// untagged nodes.
var ErrNotOwner = errors.New("tailnet peer is not this user's own device")

// ErrSelfTagged is returned when this machine is a tagged node: it has no
// user of its own, so no peer can be proved to share it.
var ErrSelfTagged = errors.New("this machine is a tagged tailnet node; dial-in identity needs a user-owned node")

// IsSelfAddr reports whether addr is one of this machine's tailnet addresses.
func (c *Client) IsSelfAddr(ctx context.Context, addr netip.Addr) (bool, error) {
	self, err := c.Self(ctx)
	if err != nil {
		return false, err
	}
	addr = addr.Unmap()
	for _, a := range self.IPs {
		if a == addr {
			return true, nil
		}
	}
	return false, nil
}

// Authorize accepts a tailnet address only when its node and this machine
// are untagged nodes of the same Tailscale user and the node is not shared
// in. Every failure, including a lookup error, refuses.
func (c *Client) Authorize(ctx context.Context, addr netip.Addr) (Peer, error) {
	self, err := c.Self(ctx)
	if err != nil {
		return Peer{}, err
	}
	if len(self.Tags) > 0 || self.Login == TaggedDevicesLogin {
		return Peer{}, ErrSelfTagged
	}
	p, err := c.Whois(ctx, addr)
	if err != nil {
		return Peer{}, err
	}
	switch {
	case len(p.Tags) > 0, p.Login == TaggedDevicesLogin:
		return p, fmt.Errorf("%w: %s is a tagged node", ErrNotOwner, p.Name)
	case p.Sharer != 0:
		return p, fmt.Errorf("%w: %s is shared in", ErrNotOwner, p.Name)
	case p.UserID == 0 || p.UserID != self.UserID:
		return p, fmt.Errorf("%w: %s belongs to another user", ErrNotOwner, p.Name)
	case self.Login != "" && p.Login != "" && p.Login != self.Login:
		return p, fmt.Errorf("%w: %s belongs to another login", ErrNotOwner, p.Name)
	}
	return p, nil
}
