// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/marcelocantos/spyder/internal/cliexit"
	"github.com/marcelocantos/spyder/internal/clitimeout"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/requester"
)

// runPending registers, lists and cancels pending actions (🎯T313).
func runPending(args []string) {
	pf, ctx, cancel := setupCommand("pending", args,
		[]string{"--install", "--launch", "--script", "--script-path", "--param", "--note", "--t3-thread", "--webhook-url", "--ttl", "--platform", "--when"},
		[]string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	sub := "list"
	if len(pf.positional) > 0 {
		sub = pf.positional[0]
	}
	switch {
	case sub == "list" && len(pf.positional) <= 1:
		dispatchAndExit(ctx, "pending", map[string]any{}, true, false)
	case sub == "cancel" && len(pf.positional) == 2:
		dispatchAndExit(ctx, "pending_cancel", map[string]any{"id": pf.positional[1]}, true, false)
	case sub == "add" && len(pf.positional) == 2:
		a := map[string]any{"device": pf.positional[1]}
		for _, key := range []string{"launch", "script-path", "note", "ttl", "platform", "when"} {
			if v := pf.flags["--"+key]; v != "" {
				a[strings.ReplaceAll(key, "-", "_")] = v
			}
		}
		if p := pf.flags["--install"]; p != "" {
			abs, err := filepath.Abs(p)
			if err != nil {
				cliexit.Errorf(1, "--install: %v", err)
			}
			a["install"] = abs
		}
		if s := pf.flags["--script"]; s != "" {
			if s == "-" {
				b, err := io.ReadAll(os.Stdin)
				if err != nil {
					cliexit.Errorf(1, "read script: %v", err)
				}
				s = string(b)
			}
			a["script"] = s
		}
		params := map[string]any{}
		for _, kv := range pf.repeats["--param"] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				fatalUsage("pending", fmt.Errorf("--param requires KEY=VALUE"))
			}
			params[k] = v
		}
		a["params"] = params
		// Report to the caller's own T3 thread unless told otherwise.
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
		dispatchAndExit(ctx, "pending_add", a, true, false)
	default:
		fatalUsage("pending", fmt.Errorf("expected add DEVICE [--when usable|idle|connected] [--install PATH [--launch BUNDLE] | --launch BUNDLE | --script SRC|- | --script-path P], list, or cancel ID"))
	}
}
