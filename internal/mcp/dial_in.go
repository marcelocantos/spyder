// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/tailnet"
)

// DialInPolicy decides who may open an app channel on spyder's dial-in
// port. Identity comes from the network, never from the hello:
//
//   - loopback, arriving on a loopback socket: this Mac's own simulators,
//     and USB devices reaching spyder through `adb reverse`;
//   - a tailnet address, arriving on one of this Mac's tailnet addresses,
//     whose node `tailscale whois` shows is an untagged, unshared node of
//     the same user as this Mac (tailnet.Client.Authorize);
//   - an address the owner listed in SPYDER_DIAL_IN_ALLOW.
//
// The admitted identity becomes the session's device id (tailnet:<node>,
// loopback, lan:<ip>), a namespace apart from every device spyder launches
// onto: a dial-in session never joins or displaces a launched one and never
// counts as a physically attached device.
type DialInPolicy struct {
	Tailnet *tailnet.Client
	// Allow is the explicit SPYDER_DIAL_IN_ALLOW list: non-tailnet,
	// non-loopback, specified unicast addresses (validated at startup).
	Allow []netip.Addr
}

// DialInConfig binds the policy to the app-channel dial-in front end.
func (h *Handler) DialInConfig(p *DialInPolicy) appchannel.DialInConfig {
	return appchannel.DialInConfig{
		Authorize: func(ctx context.Context, conn net.Conn) (string, error) {
			return authorizeDialIn(ctx, p, conn.LocalAddr(), conn.RemoteAddr())
		},
	}
}

func addrOf(a net.Addr) (netip.Addr, error) {
	if tcp, ok := a.(*net.TCPAddr); ok {
		ip, ok := netip.AddrFromSlice(tcp.IP)
		if !ok {
			return netip.Addr{}, fmt.Errorf("bad address %v", a)
		}
		return ip.Unmap(), nil
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}, err
	}
	return ap.Addr().Unmap(), nil
}

// authorizeDialIn returns the dial-in device id for an admitted peer. The
// local address is checked as well as the remote: macOS delivers a packet
// for any local address arriving on any interface (weak host model), so a
// spoofed tailnet source on the Wi-Fi interface must also fail.
func authorizeDialIn(ctx context.Context, p *DialInPolicy, local, remote net.Addr) (string, error) {
	ip, err := addrOf(remote)
	if err != nil {
		return "", err
	}
	lip, err := addrOf(local)
	if err != nil {
		return "", err
	}
	switch {
	case ip.IsLoopback():
		if !lip.IsLoopback() {
			return "", fmt.Errorf("loopback source %s on non-loopback socket %s", ip, lip)
		}
		return appchannel.DialInLoopback, nil
	case tailnet.IsTailnetAddr(ip):
		if p.Tailnet == nil {
			return "", fmt.Errorf("tailnet peer %s but tailnet identity is unavailable", ip)
		}
		mine, err := p.Tailnet.IsSelfAddr(ctx, lip)
		if err != nil {
			return "", err
		}
		if !mine {
			return "", fmt.Errorf("tailnet peer %s reached %s, which is not this Mac's tailnet address", ip, lip)
		}
		peer, err := p.Tailnet.Authorize(ctx, ip)
		if err != nil {
			return "", err
		}
		return appchannel.DialInTailnetPrefix + peer.Name, nil
	}
	if lip.IsLoopback() || tailnet.IsTailnetAddr(lip) {
		return "", fmt.Errorf("%s reached %s from outside its network", ip, lip)
	}
	for _, a := range p.Allow {
		if a == ip {
			return appchannel.DialInLANPrefix + ip.String(), nil
		}
	}
	return "", fmt.Errorf("%s is neither loopback, this user's tailnet node, nor in SPYDER_DIAL_IN_ALLOW", ip)
}

// DialInRetry is how often the daemon re-reads the tailnet and rebinds the
// dial-in addresses.
const DialInRetry = time.Minute
