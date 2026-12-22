// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/tailnet"
)

// runDialInAddress prints the address a development build bakes in so it
// opens its app channel to this Mac's spyder on every start: the MagicDNS
// name and the standard dial-in port. It reads Tailscale, not the daemon,
// so a build works while spyder restarts. The name is printed for the
// build to consume; it is never written into a repository.
func runDialInAddress() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	self, err := tailnet.New(nil).Self(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial-in-address: %v\n", err)
		os.Exit(1)
	}
	if self.DNSName == "" {
		fmt.Fprintln(os.Stderr, "dial-in-address: this node has no MagicDNS name")
		os.Exit(1)
	}
	fmt.Println(net.JoinHostPort(self.DNSName, strconv.Itoa(appchannel.DefaultDialInPort)))
}
