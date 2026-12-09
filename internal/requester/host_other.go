// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin || !cgo

package requester

import (
	"context"
	"errors"
	"net/netip"
)

type systemHost struct{}

// System is the real machine's process view. This platform cannot see
// other processes' sockets or environments, so every answer is unknown.
func System() Host { return systemHost{} }

func (systemHost) ClientPIDs(context.Context, netip.AddrPort, netip.AddrPort) ([]int, error) {
	return nil, errors.New("requester: process lookup needs macOS with cgo")
}

func (systemHost) Process(int) (string, string) { return "", "" }
