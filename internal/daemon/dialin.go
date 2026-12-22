// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/tailnet"
)

// Dial-in environment (see agents-guide "Dial-in app channels").
const (
	// DialInEnv lists the addresses to accept dial-ins on, comma-separated.
	// Unset: this machine's tailnet addresses on appchannel.DefaultDialInPort
	// (the supervised daemon only). "off" disables dial-in.
	DialInEnv = "SPYDER_DIAL_IN"
	// DialInAllowEnv lists extra peer IPs admitted without tailnet identity,
	// for lab devices that are not tailnet nodes.
	DialInAllowEnv = "SPYDER_DIAL_IN_ALLOW"
)

// startDialIn binds the dial-in port. Without SPYDER_DIAL_IN it binds the
// tailnet addresses, retrying until tailscaled is up; a guest (tree build)
// binds only what it is told to, so it never takes the supervised daemon's
// port.
func startDialIn(ctx context.Context, guest bool, handler *spydermcp.Handler, mgr *appchannel.Manager) {
	spec := strings.TrimSpace(os.Getenv(DialInEnv))
	if spec == "off" || (spec == "" && guest) {
		return
	}
	policy := &spydermcp.DialInPolicy{Tailnet: tailnet.New(nil)}
	for _, s := range strings.Split(os.Getenv(DialInAllowEnv), ",") {
		if a, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil {
			policy.LabPeers = append(policy.LabPeers, a.Unmap())
		}
	}
	cfg := handler.DialInConfig(policy)
	go func() {
		for {
			addrs := strings.Split(spec, ",")
			if spec == "" {
				addrs = tailnetAddrs(ctx, policy.Tailnet)
			}
			if len(addrs) > 0 {
				d, err := mgr.StartDialIn(addrs, cfg)
				if err != nil {
					slog.Warn("dial-in: some addresses did not bind", "error", err)
				}
				if d != nil {
					go func() { <-ctx.Done(); d.Close() }()
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(spydermcp.DialInRetry):
			}
		}
	}()
}

func tailnetAddrs(ctx context.Context, c *tailnet.Client) []string {
	qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	self, err := c.Self(qctx)
	if err != nil {
		slog.Info("dial-in: tailnet not available yet", "error", err)
		return nil
	}
	port := strconv.Itoa(appchannel.DefaultDialInPort)
	var out []string
	for _, ip := range self.IPs {
		out = append(out, net.JoinHostPort(ip.String(), port))
	}
	return out
}
