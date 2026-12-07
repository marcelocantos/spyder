// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package usbmuxstub

import (
	"net"
	"os"
	"testing"

	"github.com/danielpaulus/go-ios/ios"
)

func TestMain(m *testing.M) { os.Exit(RunTests(m.Run)) }

func TestHermetic(t *testing.T) {
	if err := Verify(); err != nil {
		t.Fatal(err)
	}
}

// A listing and a Listen subscription both go to the stub and see no devices.
func TestStubServesListAndListen(t *testing.T) {
	s, err := Start()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t.Setenv(EnvSocket, s.Path())

	list, err := ios.ListDevices()
	if err != nil || len(list.DeviceList) != 0 {
		t.Fatalf("ListDevices = %v, %v; want empty", list, err)
	}

	c, err := net.Dial("unix", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	mux := ios.NewUsbMuxConnection(ios.NewDeviceConnectionWithConn(c))
	if err := mux.Send(ios.NewListen()); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.ReadMessage(); err != nil {
		t.Fatalf("Listen got no reply: %v", err)
	}
	if got := s.Connections(); got != 2 {
		t.Errorf("connections = %d, want 2", got)
	}
}

// Verify refuses a process whose go-ios socket is not the stub's.
func TestVerifyCatchesAnEscapedSocket(t *testing.T) {
	if active == nil {
		t.Skip("live tier: no stub installed")
	}
	t.Setenv(EnvSocket, "/var/run/usbmuxd")
	if err := Verify(); err == nil {
		t.Fatal("Verify accepted the real usbmuxd socket")
	}
}

func TestVerifyCatchesAMissingStub(t *testing.T) {
	if active == nil {
		t.Skip("live tier: no stub installed")
	}
	saved := active
	active = nil
	defer func() { active = saved }()
	if err := Verify(); err == nil {
		t.Fatal("Verify accepted a process with no stub installed")
	}
}
