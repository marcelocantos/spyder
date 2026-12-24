// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package inventory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/testhome"
)

// Round 2 of the review of the standing-orders branch (🎯T315), P0.3: a
// reference that is one entry's alias and another entry's hardware id
// names two devices. It used to resolve to whichever came first, so an
// entry given another device's serial as its alias took that device's
// place.
func TestAnAliasEqualToAnotherDevicesIDResolvesToNothing(t *testing.T) {
	home := t.TempDir()
	testhome.Set(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".spyder"), 0o700); err != nil {
		t.Fatal(err)
	}
	const inv = `[
  {"alias": "FOLDSERIAL", "platform": "android", "android_serial": "LABSERIAL"},
  {"alias": "Fold", "platform": "android", "android_serial": "FOLDSERIAL"}
]`
	if err := os.WriteFile(filepath.Join(home, ".spyder", "inventory.json"), []byte(inv), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New()
	if e, ok, err := s.Resolve("FOLDSERIAL"); ok || err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("Resolve = %+v ok=%v err=%v, want an ambiguity error", e, ok, err)
	}
	if e, ok := s.Lookup("FOLDSERIAL"); ok {
		t.Fatalf("Lookup resolved an ambiguous reference to %+v", e)
	}
	// The alias alone is exact: "Fold" is the Fold, whatever else is there.
	e, ok, err := s.ByAlias("Fold")
	if err != nil || !ok || e.AndroidSerial != "FOLDSERIAL" {
		t.Fatalf("ByAlias(Fold) = %+v ok=%v err=%v", e, ok, err)
	}
	// ByAlias never matches an id.
	if _, ok, _ := s.ByAlias("LABSERIAL"); ok {
		t.Fatal("ByAlias matched a hardware id")
	}
	if claims := s.ClaimsOf("FOLDSERIAL"); len(claims) != 2 {
		t.Fatalf("claims of FOLDSERIAL = %v, want both entries", claims)
	}
	if e, ok, err := s.Resolve("LABSERIAL"); err != nil || !ok || e.Alias != "FOLDSERIAL" {
		t.Fatalf("an unambiguous id: %+v ok=%v err=%v", e, ok, err)
	}
}
