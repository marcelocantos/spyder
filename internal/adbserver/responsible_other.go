// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package adbserver

// Only macOS charges network privacy to a responsible process.
func responsibleFor(pid int) (int, string) { return 0, "" }
