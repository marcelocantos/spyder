// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package mcp

import "errors"

// cloneFile is unavailable here; the caller copies.
func cloneFile(string, string) error { return errors.New("no clonefile") }
