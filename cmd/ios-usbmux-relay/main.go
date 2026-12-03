// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// ios-usbmux-relay (🎯T257): opens a usbmux ForwardTCP tunnel to an iOS
// device's stream player loopback listener (default port 3039) and splices
// its WebSocket session directly to spyder's loopback relay (127.0.0.1:3030).
// Cleans up the usbmux forward cleanly on SIGINT/SIGTERM.

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
)

func main() {
	udid := flag.String("udid", "", "iOS device UDID")
	devPort := flag.Int("device-port", 3039, "iOS player loopback listen port")
	relayAddr := flag.String("relay", "127.0.0.1:3030", "spyder loopback relay host:port")
	flag.Parse()

	if *udid == "" {
		fmt.Fprintln(os.Stderr, "ios-usbmux-relay: --udid is required")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	adapter := device.NewIOSAdapter()
	pf, err := adapter.ForwardTCP(*udid, 0, *devPort)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ios-usbmux-relay: ForwardTCP(%s, %d): %v\n", *udid, *devPort, err)
		os.Exit(1)
	}
	defer func() {
		_ = adapter.UnforwardTCP(*udid, pf.LocalPort)
	}()

	localAddr := fmt.Sprintf("127.0.0.1:%d", pf.LocalPort)
	fmt.Printf("READY usbmux:%d -> %s -> %s\n", *devPort, localAddr, *relayAddr)

	dialer := net.Dialer{Timeout: 2 * time.Second}
	buf := make([]byte, 4096)
	for ctx.Err() == nil {
		devConn, err := dialer.DialContext(ctx, "tcp", localAddr)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(75 * time.Millisecond):
				continue
			}
		}
		_ = devConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, rerr := devConn.Read(buf)
		_ = devConn.SetReadDeadline(time.Time{})
		if rerr != nil || n == 0 {
			_ = devConn.Close()
			select {
			case <-ctx.Done():
				return
			case <-time.After(75 * time.Millisecond):
				continue
			}
		}

		relayConn, derr := dialer.DialContext(ctx, "tcp", *relayAddr)
		if derr != nil {
			_ = devConn.Close()
			fmt.Fprintf(os.Stderr, "ios-usbmux-relay: dial relay %s: %v\n", *relayAddr, derr)
			continue
		}
		if _, werr := relayConn.Write(buf[:n]); werr != nil {
			_ = devConn.Close()
			_ = relayConn.Close()
			continue
		}
		fmt.Printf("SPLICED %s <-> %s (%d initial bytes)\n", localAddr, *relayAddr, n)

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
		_ = devConn.Close()
		_ = relayConn.Close()
	}
}
