// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/inventory"
)

func TestWirelessDiscoveryReconnect(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SPYDER_DATA_DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("inventory.json", `[{"alias":"Fold","platform":"android","android_serial":"PHONE"}]`)
	write("adb", `#!/bin/sh
case "$1" in
 mdns) cat "$SPYDER_DATA_DIR/services";;
 devices) cat "$SPYDER_DATA_DIR/devices";;
 connect)
  echo "$2" >> "$SPYDER_DATA_DIR/attempts"
  echo "$2 device transport_id:3" > "$SPYDER_DATA_DIR/devices";;
 -s|-t) echo PHONE;;
 *) exit 1;;
esac
`)
	write("devices", "")
	const valid = "adb-PHONE-xyz _adb-tls-connect._tcp. 192.168.1.2:12345\n"
	write("services", valid+valid+strings.ReplaceAll(valid, "1.2:", "1.4:")+
		"adb-PHONE-abc _adb-tls-pairing._tcp. 192.168.1.2:9876\n"+
		"adb-PHONE-abc _adb._tcp. 192.168.1.2:5555\n"+
		"adb-OTHER-abc _adb-tls-connect._tcp. 192.168.1.3:4312\n"+
		"adb-PHONE-abc _adb-tls-connect._tcp. 127.0.0.1:3132\n"+
		"adb-PHONE-abc _adb-tls-connect._tcp. bad-host:5555\n")
	inv := inventory.New()
	ctx := t.Context()
	found := adbServices(ctx, "adb")
	connect(ctx, "adb", inv, found)
	connect(ctx, "adb", inv, found)
	write("devices", "") // server lost every attachment
	connect(ctx, "adb", inv, found)
	write("devices", "adb-PHONE-xyz._adb-tls-connect._tcp device transport_id:9\n")
	connect(ctx, "adb", inv, found)
	write("devices", "")
	write("services", strings.ReplaceAll(valid, "12345", "12346"))
	connect(ctx, "adb", inv, adbServices(ctx, "adb"))
	attempts, err := os.ReadFile(filepath.Join(dir, "attempts"))
	if err != nil || string(attempts) != "192.168.1.2:12345\n192.168.1.2:12345\n192.168.1.2:12346\n" {
		t.Fatalf("connections %q: %v", attempts, err)
	}
}
