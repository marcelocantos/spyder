// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T257 — Relay reachability for stream players without widening spyder's
// loopback bind (SPYDER_ADDR=127.0.0.1:3030). A device is only ever given
// the device relay port, which serves the player's relay route and nothing
// else: mapping the control port into a device hands REST and MCP to every
// app on it.
//   - Android (physical + emulator): `adb reverse tcp:<port> tcp:<port>` → player dials 127.0.0.1:<port>
//   - Physical USB iOS: usbmux forward (`ios_forward.go` ForwardTCP) into the
//     player's loopback listener (`STREAM_ADDR=usbmux:3039`), spliced on the
//     host directly to `127.0.0.1:<port>` (pure USB cable; zero LAN bind).
//   - iOS Simulator / desktop: direct `127.0.0.1:<control port>` (a process
//     on this Mac already reaches it)
// Every forward is tracked per device and torn down when the session ends.

package mcp

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
)

// Default loopback port on iOS where the stream player accepts the host's
// usbmux forward connection (STREAM_ADDR=usbmux:3039).
const iosUsbmuxPlayerPort = 3039

type iosTCPForwarder interface {
	ForwardTCP(id string, localPort, devicePort int) (device.PortForward, error)
	UnforwardTCP(id string, localPort int) error
}

// Test seams for 🎯T257.
var (
	reverseStreamRelay = func(id string, port int) error {
		return device.NewAndroidAdapter().ReverseTCP(id, port)
	}
	unreverseStreamRelay = func(id string, port int) error {
		return device.NewAndroidAdapter().UnreverseTCP(id, port)
	}
)

type playerForwardTracker struct {
	mu       sync.Mutex
	cleanups map[string]func()
}

func (t *playerForwardTracker) replace(deviceID string, cleanup func()) {
	t.mu.Lock()
	if t.cleanups == nil {
		t.cleanups = make(map[string]func())
	}
	prev := t.cleanups[deviceID]
	if cleanup != nil {
		t.cleanups[deviceID] = cleanup
	} else {
		delete(t.cleanups, deviceID)
	}
	t.mu.Unlock()
	if prev != nil {
		prev()
	}
}

func (t *playerForwardTracker) cleanup(deviceID string) {
	t.mu.Lock()
	prev := t.cleanups[deviceID]
	delete(t.cleanups, deviceID)
	t.mu.Unlock()
	if prev != nil {
		prev()
	}
}

func (t *playerForwardTracker) cleanupAll() {
	t.mu.Lock()
	all := t.cleanups
	t.cleanups = nil
	t.mu.Unlock()
	for _, fn := range all {
		if fn != nil {
			fn()
		}
	}
}

// relayPorts are the two places a stream player can reach the relay.
type relayPorts struct {
	// Device is the loopback listener that serves the player's relay route
	// and nothing else. It is the only port spyder maps into a device.
	Device int
	// Control is the daemon's main port. It also serves REST and MCP, so it
	// is only ever named to a player that runs on this Mac or that reaches
	// the Mac over a network the owner chose to bind (SPYDER_ADDR).
	Control int
	// DeviceErr says why there is no Device listener.
	DeviceErr error
}

// device is the port to map into a device, or why there is none. It never
// falls back to the control port: that would hand every app on the device
// the daemon's control API.
func (p relayPorts) device() (int, error) {
	if p.Device > 0 {
		return p.Device, nil
	}
	if p.DeviceErr != nil {
		return 0, fmt.Errorf("the device relay listener is not running (%w); set %s to a free loopback address and restart spyder", p.DeviceErr, DeviceRelayAddrEnv)
	}
	return 0, fmt.Errorf("the device relay listener is not running; restart spyder")
}

// DeviceRelayAddrEnv overrides the device relay listener's address
// (default: 127.0.0.1, the main port + 4).
const DeviceRelayAddrEnv = "SPYDER_DEVICE_RELAY_ADDR"

// setupPlayerRelayForward establishes a USB-scoped path from the target device
// to spyder's loopback device relay at 127.0.0.1:<ports.Device> and returns the
// STREAM_ADDR the player should use along with a cleanup callback.
func setupPlayerRelayForward(adapter any, platform, deviceID string, ports relayPorts) (string, func(), error) {
	if ports.Control <= 0 {
		ports.Control = 3030
	}
	switch strings.ToLower(platform) {
	case "desktop":
		return fmt.Sprintf("127.0.0.1:%d", ports.Control), nil, nil

	case "android":
		relayPort, err := ports.device()
		if err != nil {
			return "", nil, err
		}
		// A daemon from before the device relay mapped the control port
		// into the device; that mapping outlives the daemon. Remove it.
		if ports.Control != relayPort {
			if err := unreverseStreamRelay(deviceID, ports.Control); err != nil {
				slog.Debug("stream_forward: no control-port reverse to remove", "device", deviceID, "port", ports.Control, "err", err)
			}
		}
		if err := reverseStreamRelay(deviceID, relayPort); err != nil {
			if strings.HasPrefix(deviceID, "emulator-") {
				slog.Warn("stream_forward: adb reverse failed on emulator, falling back to 10.0.2.2",
					"device", deviceID, "err", err)
				return fmt.Sprintf("10.0.2.2:%d", relayPort), nil, nil
			}
			return "", nil, fmt.Errorf("adb reverse tcp:%d on %s: %w", relayPort, deviceID, err)
		}
		cleanup := func() {
			if err := unreverseStreamRelay(deviceID, relayPort); err != nil {
				slog.Debug("stream_forward: adb reverse --remove", "device", deviceID, "port", relayPort, "err", err)
			}
		}
		return fmt.Sprintf("127.0.0.1:%d", relayPort), cleanup, nil

	case "ios":
		if device.IsSimulatorID(deviceID) {
			return fmt.Sprintf("127.0.0.1:%d", ports.Control), nil, nil
		}
		if fwd, ok := adapter.(iosTCPForwarder); ok {
			relayPort, perr := ports.device()
			if perr != nil {
				return "", nil, perr
			}
			pf, err := fwd.ForwardTCP(deviceID, 0, iosUsbmuxPlayerPort)
			if err == nil {
				stopSplice := startIOSUsbmuxSplice(pf.LocalPort, relayPort)
				cleanup := func() {
					stopSplice()
					if uerr := fwd.UnforwardTCP(deviceID, pf.LocalPort); uerr != nil {
						slog.Debug("stream_forward: unforward ios", "device", deviceID, "local_port", pf.LocalPort, "err", uerr)
					}
				}
				return fmt.Sprintf("usbmux:%d", iosUsbmuxPlayerPort), cleanup, nil
			}
			slog.Warn("stream_forward: ios usbmux ForwardTCP failed, falling back to LAN host",
				"device", deviceID, "err", err)
		}
		host, herr := pickAppChannelHost(platform, deviceID)
		if herr != nil {
			return "", nil, herr
		}
		return fmt.Sprintf("%s:%d", host, ports.Control), nil, nil

	default:
		host, err := pickAppChannelHost(platform, deviceID)
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("%s:%d", host, ports.Control), nil, nil
	}
}

// startIOSUsbmuxSplice connects through the host's usbmux ForwardTCP local
// port to the iOS player's 127.0.0.1:3039 listener, waits for the player's
// WebSocket Upgrade bytes (so retries while the app boots never open dead
// sockets to the relay), and splices bidirectionally to 127.0.0.1:<relayPort>.
func startIOSUsbmuxSplice(usbmuxLocalPort, relayPort int) func() {
	ctx, cancel := context.WithCancel(context.Background())
	var (
		mu     sync.Mutex
		conns  = map[net.Conn]struct{}{}
		closed bool
	)
	track := func(c net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return false
		}
		conns[c] = struct{}{}
		return true
	}
	untrack := func(c net.Conn) {
		mu.Lock()
		delete(conns, c)
		mu.Unlock()
	}

	usbmuxAddr := fmt.Sprintf("127.0.0.1:%d", usbmuxLocalPort)
	relayAddr := fmt.Sprintf("127.0.0.1:%d", relayPort)

	go func() {
		dialer := net.Dialer{Timeout: 2 * time.Second}
		buf := make([]byte, 4096)
		for ctx.Err() == nil {
			devConn, err := dialer.DialContext(ctx, "tcp", usbmuxAddr)
			if err != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(75 * time.Millisecond):
					continue
				}
			}
			if !track(devConn) {
				_ = devConn.Close()
				return
			}
			// Wait for the player's initial HTTP WebSocket upgrade bytes.
			// While the app is still booting, usbmux closes immediately (EOF).
			_ = devConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, rerr := devConn.Read(buf)
			_ = devConn.SetReadDeadline(time.Time{})
			if rerr != nil || n == 0 {
				untrack(devConn)
				_ = devConn.Close()
				select {
				case <-ctx.Done():
					return
				case <-time.After(75 * time.Millisecond):
					continue
				}
			}
			relayConn, derr := dialer.DialContext(ctx, "tcp", relayAddr)
			if derr != nil {
				untrack(devConn)
				_ = devConn.Close()
				slog.Warn("stream_forward: dial loopback relay failed", "addr", relayAddr, "err", derr)
				return
			}
			if !track(relayConn) {
				untrack(devConn)
				_ = devConn.Close()
				_ = relayConn.Close()
				return
			}
			if _, werr := relayConn.Write(buf[:n]); werr != nil {
				untrack(devConn)
				untrack(relayConn)
				_ = devConn.Close()
				_ = relayConn.Close()
				return
			}
			done := make(chan struct{}, 2)
			go func() {
				_, _ = io.Copy(relayConn, devConn)
				if tc, ok := relayConn.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(devConn, relayConn)
				if tc, ok := devConn.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				done <- struct{}{}
			}()
			select {
			case <-done:
			case <-ctx.Done():
			}
			untrack(devConn)
			untrack(relayConn)
			_ = devConn.Close()
			_ = relayConn.Close()
			// One session per launch; wait for cleanup or reconnect.
			return
		}
	}()

	return func() {
		cancel()
		mu.Lock()
		closed = true
		active := make([]net.Conn, 0, len(conns))
		for c := range conns {
			active = append(active, c)
		}
		conns = nil
		mu.Unlock()
		for _, c := range active {
			_ = c.Close()
		}
	}
}

func (t *playerForwardTracker) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.cleanups)
}
