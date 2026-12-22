// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/tailnet"
)

// DialInPolicy decides who may open an app channel on spyder's dial-in port
// and which device the session belongs to. The channel above the
// connection is the ordinary one; this only replaces "spyder launched it"
// as the reason to trust the peer.
type DialInPolicy struct {
	// Tailnet authorises 100.64/10 and fd7a:115c:a1e0::/48 peers by
	// Tailscale identity: same user as this machine.
	Tailnet *tailnet.Client
	// LabPeers admits LAN addresses that are not on the tailnet: the
	// explicit list (SPYDER_DIAL_IN_ALLOW) and the Wi-Fi address of any
	// Android device attached to this Mac by USB.
	LabPeers []netip.Addr
}

// DialInConfig binds the policy to this handler's device view.
func (h *Handler) DialInConfig(p *DialInPolicy) appchannel.DialInConfig {
	return appchannel.DialInConfig{
		Authorize: func(ctx context.Context, remote net.Addr) (string, error) {
			return h.authorizeDialIn(ctx, p, remote)
		},
		Resolve: func(remote net.Addr, peer string, hello *appchannel.Hello) string {
			return h.resolveDialInDevice(peer, hello)
		},
	}
}

func addrOf(remote net.Addr) (netip.Addr, error) {
	ap, err := netip.ParseAddrPort(remote.String())
	if err != nil {
		return netip.Addr{}, err
	}
	return ap.Addr().Unmap(), nil
}

func (h *Handler) authorizeDialIn(ctx context.Context, p *DialInPolicy, remote net.Addr) (string, error) {
	ip, err := addrOf(remote)
	if err != nil {
		return "", err
	}
	switch {
	case ip.IsLoopback():
		return "loopback", nil
	case tailnet.IsTailnetAddr(ip):
		if p.Tailnet == nil {
			return "", fmt.Errorf("tailnet peer %s but tailnet identity is unavailable", ip)
		}
		peer, err := p.Tailnet.Authorize(ctx, ip)
		if err != nil {
			return "", err
		}
		return "tailnet:" + peer.Name, nil
	}
	for _, a := range p.LabPeers {
		if a == ip {
			return "lan:" + ip.String(), nil
		}
	}
	if serial := h.labDeviceAt(ip); serial != "" {
		return "lab:" + serial, nil
	}
	return "", fmt.Errorf("%s is neither a tailnet node of this user nor a lab device", ip)
}

// labDeviceAt returns the serial of a USB-attached Android device whose
// Wi-Fi address (from the LAN probe) is ip.
func (h *Handler) labDeviceAt(ip netip.Addr) string {
	for _, d := range h.lanTargets("") {
		st := h.lanStatusFor(d.UUID)
		if st != nil && st.WiFi != nil && st.WiFi.IP == ip.String() {
			return d.UUID
		}
	}
	return ""
}

// resolveDialInDevice picks the device id the session is keyed under, so
// tools addressed by device + bundle find it. Order: the lab device the
// peer was admitted as; an attached Android device whose model is the one
// the app reported, when exactly one matches; the peer label.
func (h *Handler) resolveDialInDevice(peer string, hello *appchannel.Hello) string {
	if serial, ok := strings.CutPrefix(peer, "lab:"); ok {
		return serial
	}
	if model := hello.Device["model"]; model != "" {
		var match string
		n := 0
		for _, d := range h.listDevices("android").devices {
			if d.Model == model {
				match = d.UUID
				n++
			}
		}
		if n == 1 {
			return match
		}
	}
	return peer
}

// DialInRetry is how often the daemon retries binding the tailnet address
// when tailscaled was not up at start.
const DialInRetry = time.Minute
