// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"slices"
	"testing"
)

// Only mappings whose host end is the control port are swept; the device
// relay, app channels and other ports stay.
func TestReversesToHostPort(t *testing.T) {
	list := "UsbFfs tcp:3030 tcp:3030\nUsbFfs tcp:3034 tcp:3034\nUsbFfs tcp:9999 tcp:3030\nUsbFfs tcp:5555 tcp:40000\nUsbFfs localabstract:x tcp:3030\n\n"
	got := reversesToHostPort(list, 3030)
	if want := []string{"tcp:3030", "tcp:9999"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := reversesToHostPort("", 3030); len(got) != 0 {
		t.Fatalf("empty list gave %v", got)
	}
}
