// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package usbmuxstub keeps hermetic tests away from the real usbmuxd.
//
// Every iOS path in spyder reaches usbmuxd through go-ios, which dials
// the socket named by USBMUXD_SOCKET_ADDRESS (default /var/run/usbmuxd).
// A test that lists or resolves devices without this stub talks to the
// lab's real phones: the daemon's logs show their serials, and a test
// run can wedge usbmuxd's session table. This package serves a usbmuxd
// look-alike that has no devices, points go-ios at it, and counts the
// connections, so a test can prove the stub, not the real socket, took
// them. It is the usbmux counterpart of package adbstub.
package usbmuxstub

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/marcelocantos/spyder/internal/adbstub"
	"howett.net/plist"
)

// EnvSocket is the variable go-ios reads for the usbmuxd socket address.
const EnvSocket = "USBMUXD_SOCKET_ADDRESS"

const (
	headerLen = 16 // length, version, request, tag: four little-endian uint32s
	// maxPayload bounds a request: usbmux messages are small plists, and
	// a corrupt length must not allocate gigabytes.
	maxPayload = 1 << 20
	// resultBadDev is usbmuxd's Result number for "no such device".
	resultBadDev = 2
	// usbmuxPlistVersion and usbmuxPlistRequest are the header values
	// go-ios writes and expects for plist messages.
	usbmuxPlistVersion = 1
	usbmuxPlistRequest = 8
)

// Server is a usbmuxd that has no devices. It answers ListDevices with an
// empty list, Listen with success (then stays quiet, as usbmuxd does when
// nothing attaches) and every other request with "no such device".
type Server struct {
	dir   string
	path  string
	ln    net.Listener
	conns atomic.Int64
	wg    sync.WaitGroup
}

// Start serves a stub usbmuxd on a new unix socket.
func Start() (*Server, error) {
	// Unix socket paths are limited to ~104 bytes on macOS; keep names short.
	dir, err := os.MkdirTemp("", "spyder-umx-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "u.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("listen on stub usbmuxd socket: %w", err)
	}
	s := &Server{dir: dir, path: path, ln: ln}
	s.wg.Add(1)
	go s.accept()
	return s, nil
}

// Path is the socket the stub listens on.
func (s *Server) Path() string { return s.path }

// Connections is how many connections the stub has accepted.
func (s *Server) Connections() int { return int(s.conns.Load()) }

// Close stops the server and removes its socket.
func (s *Server) Close() {
	_ = s.ln.Close()
	s.wg.Wait()
	_ = os.RemoveAll(s.dir)
}

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.conns.Add(1)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer c.Close()
			serve(c)
		}()
	}
}

// serve answers requests until the client hangs up.
func serve(c net.Conn) {
	for {
		var hdr [headerLen]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		length := binary.LittleEndian.Uint32(hdr[0:4])
		tag := binary.LittleEndian.Uint32(hdr[12:16])
		if length < headerLen || length-headerLen > maxPayload {
			return
		}
		payload := make([]byte, length-headerLen)
		if _, err := io.ReadFull(c, payload); err != nil {
			return
		}
		var req struct{ MessageType string }
		if _, err := plist.Unmarshal(payload, &req); err != nil {
			return
		}
		var reply any
		switch req.MessageType {
		case "ListDevices":
			reply = ios.DeviceList{DeviceList: []ios.DeviceEntry{}}
		case "Listen":
			reply = map[string]any{"MessageType": "Result", "Number": 0}
		default:
			reply = map[string]any{"MessageType": "Result", "Number": resultBadDev}
		}
		body, err := plist.Marshal(reply, plist.XMLFormat)
		if err != nil {
			return
		}
		out := make([]byte, headerLen, headerLen+len(body))
		binary.LittleEndian.PutUint32(out[0:4], uint32(headerLen+len(body)))
		binary.LittleEndian.PutUint32(out[4:8], usbmuxPlistVersion)
		binary.LittleEndian.PutUint32(out[8:12], usbmuxPlistRequest)
		binary.LittleEndian.PutUint32(out[12:16], tag)
		if _, err := c.Write(append(out, body...)); err != nil {
			return
		}
	}
}

// active is the stub RunTests installed for this process.
var active *Server

// Active returns the stub installed for this process, or nil when none is
// (a live tier, or a TestMain that does not call RunTests).
func Active() *Server { return active }

// RunTests is a TestMain body: unless a live tier is enabled it starts the
// stub, points go-ios at it, runs the tests and returns their exit code.
func RunTests(run func() int) int {
	if adbstub.LiveRequested() {
		return run()
	}
	s, err := Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "usbmuxstub:", err)
		return 1
	}
	defer s.Close()
	if err := os.Setenv(EnvSocket, s.Path()); err != nil {
		fmt.Fprintln(os.Stderr, "usbmuxstub:", err)
		return 1
	}
	active = s
	return run()
}

// Verify proves the process is hermetic: go-ios resolves its usbmuxd
// socket to the stub, and a real go-ios device listing reaches the stub
// (the connection count rises) and returns no devices. It returns nil
// without checking when a live tier is enabled. A package's guard test
// calls it; it fails if the TestMain forgot to install the stub, if
// something reset the variable, or if go-ios stopped honouring it.
func Verify() error {
	if adbstub.LiveRequested() {
		return nil
	}
	s := active
	if s == nil {
		return errors.New("usbmuxstub is not installed: wrap this package's TestMain in usbmuxstub.RunTests")
	}
	if got, want := ios.GetUsbmuxdSocket(), "unix://"+s.Path(); got != want {
		return fmt.Errorf("go-ios would dial %q, not the stub %q: a test run can reach the real usbmuxd", got, want)
	}
	before := s.Connections()
	list, err := ios.ListDevices()
	if err != nil {
		return fmt.Errorf("listing devices through the stub: %w", err)
	}
	if len(list.DeviceList) != 0 {
		return fmt.Errorf("the stub listed %d devices, want none", len(list.DeviceList))
	}
	if s.Connections() <= before {
		return errors.New("go-ios listed devices without connecting to the stub")
	}
	return nil
}
