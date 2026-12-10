// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin && cgo

package vdevidle

import (
	"os"
	"testing"
)

func TestFootprintReadsThisProcess(t *testing.T) {
	fp, ok := footprint(os.Getpid())
	if !ok || fp < 1<<20 {
		t.Fatalf("footprint of this process: %d %v", fp, ok)
	}
	if _, ok := footprint(-5); ok {
		t.Error("footprint of a bad pid succeeded")
	}
}
