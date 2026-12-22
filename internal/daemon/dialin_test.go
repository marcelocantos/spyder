// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"slices"
	"testing"
)

func TestParseDialInSpec(t *testing.T) {
	got, err := parseDialInSpec(" 127.0.0.1:3033 , 192.168.1.5:3033,[fd7a:115c:a1e0::1]:3033,")
	want := []string{"127.0.0.1:3033", "192.168.1.5:3033", "[fd7a:115c:a1e0::1]:3033"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v %v, want %v", got, err, want)
	}
	for _, bad := range []string{":3033", "0.0.0.0:3033", "[::]:3033", "localhost:3033", "192.168.1.5", "192.168.1.5:0",
		"224.0.0.1:3033", "127.0.0.1:3033,oops", "  ,  "} {
		if got, err := parseDialInSpec(bad); err == nil {
			t.Errorf("%q accepted as %v", bad, got)
		}
	}
}

func TestParseDialInAllow(t *testing.T) {
	got, err := parseDialInAllow(" 192.168.1.50 ,10.0.0.7,")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v %v", got, err)
	}
	if got, err := parseDialInAllow(""); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	for _, bad := range []string{"0.0.0.0/0", "::/0", "0.0.0.0", "::", "192.168.1.0/24", "192.168.1.5:3033",
		"lab-phone", "127.0.0.1", "100.80.0.1", "fd7a:115c:a1e0::5", "224.0.0.1", "192.168.1.5,nope"} {
		if got, err := parseDialInAllow(bad); err == nil {
			t.Errorf("%q accepted as %v", bad, got)
		}
	}
}
