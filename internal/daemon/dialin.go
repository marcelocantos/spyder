// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"fmt"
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
	// DialInEnv lists the addresses to accept dial-ins on, comma-separated
	// literal ip:port pairs. Unset: this machine's tailnet addresses and
	// 127.0.0.1 on appchannel.DefaultDialInPort (the supervised daemon
	// only). "off" disables dial-in. Wildcard binds are refused.
	DialInEnv = "SPYDER_DIAL_IN"
	// DialInAllowEnv lists extra peer IPs admitted without tailnet identity,
	// for lab devices that are not tailnet nodes. Literal unicast addresses
	// only: no CIDRs, wildcards, loopback or tailnet addresses.
	DialInAllowEnv = "SPYDER_DIAL_IN_ALLOW"
)

// parseDialInSpec validates SPYDER_DIAL_IN. Every entry must be a literal,
// specified ip:port; anything else is an error, never silently skipped.
func parseDialInSpec(spec string) ([]string, error) {
	var out []string
	for _, raw := range strings.Split(spec, ",") {
		e := strings.TrimSpace(raw)
		if e == "" {
			continue
		}
		ap, err := netip.ParseAddrPort(e)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not a literal ip:port", DialInEnv, e)
		}
		ip := ap.Addr().Unmap()
		switch {
		case ip.IsUnspecified():
			return nil, fmt.Errorf("%s: %q binds every interface; name the address", DialInEnv, e)
		case ip.IsMulticast():
			return nil, fmt.Errorf("%s: %q is a multicast address", DialInEnv, e)
		case ap.Port() == 0:
			return nil, fmt.Errorf("%s: %q needs a port", DialInEnv, e)
		}
		out = append(out, netip.AddrPortFrom(ip, ap.Port()).String())
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no addresses in %q", DialInEnv, spec)
	}
	return out, nil
}

// parseDialInAllow validates SPYDER_DIAL_IN_ALLOW.
func parseDialInAllow(spec string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, raw := range strings.Split(spec, ",") {
		e := strings.TrimSpace(raw)
		if e == "" {
			continue
		}
		a, err := netip.ParseAddr(e)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not a single IP address (no CIDRs, ports or names)", DialInAllowEnv, e)
		}
		a = a.Unmap()
		switch {
		case a.IsUnspecified(), a.IsMulticast():
			return nil, fmt.Errorf("%s: %q is not a host address", DialInAllowEnv, e)
		case a.IsLoopback():
			return nil, fmt.Errorf("%s: %q is loopback, which is always admitted", DialInAllowEnv, e)
		case tailnet.IsTailnetAddr(a):
			return nil, fmt.Errorf("%s: %q is a tailnet address; tailnet peers are admitted by Tailscale identity only", DialInAllowEnv, e)
		}
		out = append(out, a)
	}
	return out, nil
}

// startDialIn binds the dial-in port. Without SPYDER_DIAL_IN it binds the
// tailnet addresses and loopback, re-reading the tailnet every DialInRetry
// so a late tailscaled, a failed bind or a changed address recovers; a
// guest (tree build) binds only what it is told to, so it never takes the
// supervised daemon's port. A malformed setting disables dial-in loudly.
func startDialIn(ctx context.Context, guest bool, handler *spydermcp.Handler, mgr *appchannel.Manager) {
	spec := strings.TrimSpace(os.Getenv(DialInEnv))
	if spec == "off" || (spec == "" && guest) {
		return
	}
	var fixed []string
	if spec != "" {
		var err error
		if fixed, err = parseDialInSpec(spec); err != nil {
			slog.Error("dial-in disabled: bad setting", "error", err)
			return
		}
	}
	allow, err := parseDialInAllow(os.Getenv(DialInAllowEnv))
	if err != nil {
		slog.Error("dial-in disabled: bad setting", "error", err)
		return
	}
	policy := &spydermcp.DialInPolicy{Tailnet: tailnet.New(nil), Allow: allow}
	d, err := mgr.NewDialIn(handler.DialInConfig(policy))
	if err != nil {
		slog.Error("dial-in disabled", "error", err)
		return
	}
	go func() {
		defer d.Close()
		lastErr := ""
		var addrs []string
		for {
			if fixed != nil {
				addrs = fixed
			} else {
				addrs = defaultDialInAddrs(ctx, policy.Tailnet, addrs)
			}
			msg := ""
			if err := d.Reconcile(addrs); err != nil {
				msg = err.Error()
			}
			if msg != lastErr && msg != "" {
				slog.Warn("dial-in: some addresses did not bind; retrying", "error", msg, "bound", d.Addrs())
			}
			lastErr = msg
			select {
			case <-ctx.Done():
				return
			case <-time.After(spydermcp.DialInRetry):
			}
		}
	}()
}

// defaultDialInAddrs is loopback plus this machine's current tailnet
// addresses on the standard port. Loopback serves simulators and USB
// devices through adb reverse even while the tailnet is down. When the
// tailnet cannot be read, the previous set stands: a failed lookup must
// not close sockets that still work.
func defaultDialInAddrs(ctx context.Context, c *tailnet.Client, prev []string) []string {
	port := strconv.Itoa(appchannel.DefaultDialInPort)
	out := []string{net.JoinHostPort("127.0.0.1", port)}
	qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	self, err := c.Self(qctx)
	if err != nil {
		slog.Debug("dial-in: tailnet not available", "error", err)
		if prev != nil {
			return prev
		}
		return out
	}
	for _, ip := range self.IPs {
		out = append(out, net.JoinHostPort(ip.String(), port))
	}
	return out
}
