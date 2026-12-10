// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin || !cgo

package vdevidle

// footprint is unavailable here; the watcher uses the resident set.
func footprint(int) (int64, bool) { return 0, false }
