// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/marcelocantos/spyder/internal/cliexit"
	"github.com/marcelocantos/spyder/internal/clitimeout"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/requester"
	"io"
)

// runOrder adds, lists and removes standing orders (🎯T315).
func runOrder(args []string) {
	pf, ctx, cancel := setupCommand("order", args,
		[]string{"--bundle-id", "--device", "--glob", "--command", "--when", "--name", "--t3-thread", "--webhook-url", "--launch", "--relaunch", "--warn-action", "--warn-seconds"},
		[]string{"--json", "--adopt"}, clitimeout.DefaultRead)
	defer cancel()
	sub := "list"
	if len(pf.positional) > 0 {
		sub = pf.positional[0]
	}
	switch {
	case sub == "list" && len(pf.positional) <= 1:
		dispatchAndExit(ctx, "orders", map[string]any{}, true, false)
	case sub == "remove" && len(pf.positional) == 2:
		dispatchAndExit(ctx, "order_remove", map[string]any{"id": pf.positional[1]}, true, false)
	case sub == "add" && len(pf.positional) == 1:
		a := map[string]any{}
		for _, key := range []string{"bundle-id", "glob", "command", "name", "launch", "when", "relaunch", "warn-action", "warn-seconds"} {
			if v := pf.flags["--"+key]; v != "" {
				a[strings.ReplaceAll(key, "-", "_")] = v
			}
		}
		if pf.bools["--adopt"] {
			a["adopt"] = true
		}
		devices := pf.repeats["--device"]
		if len(devices) == 0 {
			fatalUsage("order", fmt.Errorf("--device is required, once per device: an order never matches devices by platform or pattern"))
		}
		a["devices"] = devices
		thread := pf.flags["--t3-thread"]
		if thread == "" {
			thread = os.Getenv(requester.ThreadEnv)
		}
		if thread != "" {
			a["t3_thread"] = thread
		}
		if w := pf.flags["--webhook-url"]; w != "" {
			if w == "-" {
				b, err := io.ReadAll(io.LimitReader(os.Stdin, notify.MaxWebhookURLBytes+1))
				if err != nil {
					cliexit.Errorf(1, "read webhook URL: %v", err)
				}
				w = strings.TrimSpace(string(b))
			}
			a["webhook_url"] = w
		}
		dispatchAndExit(ctx, "order_add", a, true, false)
	default:
		fatalUsage("order", fmt.Errorf("expected add --bundle-id ID --device ALIAS [--device ALIAS]... (--glob PATTERN | --command 'EXE ARGS') [--when idle|usable] [--launch true|false] [--relaunch true|false] [--warn-action ACTION [--warn-seconds N]] [--adopt] [--name TEXT] [--t3-thread ID] [--webhook-url URL|-], list, or remove ID"))
	}
}
