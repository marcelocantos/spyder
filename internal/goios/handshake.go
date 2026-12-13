// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package goios

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	iohttp "github.com/danielpaulus/go-ios/ios/http"
)

// handshakeTimeout bounds the RSD dial and handshake, the part of a
// resolve that holds the device's initializer lock. It is just under
// resolveTimeout, so a handshake that hangs has given the lock back by
// the time its caller gives up, instead of holding it for good and
// queueing every later resolve of the device behind it (Pippa and two
// devices on :3030, 2026-12-13). A variable so tests can shorten it.
var handshakeTimeout = resolveTimeout - 2*time.Second

// rsdHandshake dials the device's RSD service through its tunnel and
// reads the handshake, on a connection spyder owns, under a deadline.
//
// go-ios's own path (ios.NewWithAddrPortDevice and RsdService.Handshake)
// dials and reads with no deadline and gives the caller no handle on the
// connection, so a wedged tunnel blocks it for ever while it holds the
// lock. Here the connection carries a deadline that fails every read and
// write when it passes, and is closed when ctx ends, so the call always
// returns. The protocol is go-ios's, step for step: the same dial (the
// userspace tunnel's address prelude, or a direct TUN connection), its
// exported HTTP/2 and XPC setup, and the handshake message parsed the
// way RsdService.Handshake parses it.
func rsdHandshake(ctx context.Context, address string, port int, dev ios.DeviceEntry) (ios.RsdHandshakeResponse, error) {
	deadline := time.Now().Add(handshakeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn, err := dialRSD(ctx, address, port, dev, deadline)
	if err != nil {
		return ios.RsdHandshakeResponse{}, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		return ios.RsdHandshakeResponse{}, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	h, err := iohttp.NewHttpConnection(conn)
	if err != nil {
		return ios.RsdHandshakeResponse{}, deadlineErr(ctx, deadline, fmt.Errorf("RSD HTTP/2 setup: %w", err))
	}
	defer h.Close()
	x, err := ios.CreateXpcConnection(h)
	if err != nil {
		return ios.RsdHandshakeResponse{}, deadlineErr(ctx, deadline, fmt.Errorf("RSD XPC setup: %w", err))
	}
	m, err := x.ReceiveOnClientServerStream()
	if err != nil {
		return ios.RsdHandshakeResponse{}, deadlineErr(ctx, deadline, fmt.Errorf("RSD handshake: %w", err))
	}
	return parseRSDHandshake(m)
}

// rsdHandshakeFn is rsdHandshake; tests replace it.
var rsdHandshakeFn = rsdHandshake

// ErrHandshakeTimeout says the RSD handshake did not finish within
// handshakeTimeout: the device's tunnel accepted the connection and then
// said nothing, which is a wedged tunnel, not a device that is gone.
var ErrHandshakeTimeout = errors.New("RSD handshake timed out")

func deadlineErr(ctx context.Context, deadline time.Time, err error) error {
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("%w (%v)", ctx.Err(), err)
	case !time.Now().Before(deadline):
		return fmt.Errorf("%w after %s: %v", ErrHandshakeTimeout, handshakeTimeout, err)
	}
	return err
}

// dialRSD opens the connection go-ios's ConnectTUNDevice opens, with a
// deadline on the dial and on the userspace tunnel's address prelude.
func dialRSD(ctx context.Context, address string, port int, dev ios.DeviceEntry, deadline time.Time) (*net.TCPConn, error) {
	d := net.Dialer{Deadline: deadline, KeepAlive: time.Second}
	if !dev.UserspaceTUN {
		c, err := d.DialContext(ctx, "tcp6", net.JoinHostPort(address, strconv.Itoa(port)))
		if err != nil {
			return nil, deadlineErr(ctx, deadline, fmt.Errorf("connect RSD %s:%d: %w", address, port, err))
		}
		return c.(*net.TCPConn), nil
	}
	ip := net.ParseIP(address)
	if ip == nil || ip.To4() != nil || port < 1 || port > 65535 || dev.UserspaceTUNPort < 1 || dev.UserspaceTUNPort > 65535 {
		return nil, fmt.Errorf("invalid userspace tunnel destination %q port %d (tunnel port %d)", address, port, dev.UserspaceTUNPort)
	}
	c, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(dev.UserspaceTUNHost, strconv.Itoa(dev.UserspaceTUNPort)))
	if err != nil {
		return nil, deadlineErr(ctx, deadline, fmt.Errorf("connect the userspace tunnel %s:%d: %w", dev.UserspaceTUNHost, dev.UserspaceTUNPort, err))
	}
	conn := c.(*net.TCPConn)
	_ = conn.SetDeadline(deadline)
	prelude := append(ip.To16(), make([]byte, 4)...)
	binary.LittleEndian.PutUint32(prelude[16:], uint32(port))
	if _, err := conn.Write(prelude); err != nil {
		conn.Close()
		return nil, deadlineErr(ctx, deadline, fmt.Errorf("address the device through the userspace tunnel: %w", err))
	}
	return conn, nil
}

// parseRSDHandshake reads the handshake message as go-ios's
// RsdService.Handshake does, without its panics on a malformed message.
func parseRSDHandshake(m map[string]any) (ios.RsdHandshakeResponse, error) {
	udid := ""
	if props, ok := m["Properties"].(map[string]any); ok {
		udid, _ = props["UniqueDeviceID"].(string)
	}
	if udid == "" {
		return ios.RsdHandshakeResponse{}, errors.New("RSD handshake: could not read UDID")
	}
	if m["MessageType"] != "Handshake" {
		return ios.RsdHandshakeResponse{}, fmt.Errorf("RSD handshake: unexpected message %v", m["MessageType"])
	}
	services, _ := m["Services"].(map[string]any)
	out := map[string]ios.RsdServiceEntry{}
	for name, v := range services {
		entry, _ := v.(map[string]any)
		ps, _ := entry["Port"].(string)
		p, err := strconv.ParseUint(ps, 10, 32)
		if err != nil {
			return ios.RsdHandshakeResponse{}, fmt.Errorf("RSD handshake: service %s has port %q: %w", name, ps, err)
		}
		out[name] = ios.RsdServiceEntry{Port: uint32(p)}
	}
	return ios.RsdHandshakeResponse{Udid: udid, Services: out}, nil
}
