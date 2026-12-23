// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package linkhistory

import (
	"context"
	"os"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/usbspeed"
)

// TestAndroidLinks_Live reads the real adb census and IOUSB snapshot and
// expects the named device to have a link. It needs a USB-attached
// Android device enrolled in the inventory.
func TestAndroidLinks_Live(t *testing.T) {
	serial := os.Getenv("SPYDER_LIVE_ANDROID_SERIAL")
	if serial == "" {
		t.Skip("SPYDER_LIVE_ANDROID_SERIAL not set")
	}
	ctx := context.Background()
	rows, err := adbserver.Census(ctx, "adb")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := usbspeed.ReadCensus()
	if err != nil {
		t.Fatal(err)
	}
	inv := inventory.New()
	links := AndroidLinks(rows, func(tr adbserver.Transport) string { return tr.Serial(ctx, inv) }, usbspeed.ParseCensusDetail(raw))
	l, ok := links[serial]
	if !ok {
		t.Fatalf("%s not in links: %+v", serial, links)
	}
	t.Logf("%s: %+v", serial, l)
	if l.Transport == "" || l.Auth == "" {
		t.Errorf("incomplete link %+v", l)
	}
}
