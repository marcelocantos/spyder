// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/cliexit"
)

// Pigeon player binding on the CLI (🎯T93.2).

// pairSession bounds a whole `spyder pair` run: the token lives 5 minutes
// and the code decision may take a little longer.
const pairSession = 8 * time.Minute

// pairInfo mirrors pigeonback.PairingInfo.
type pairInfo struct {
	ID          string `json:"pairing_id"`
	State       string `json:"state"`
	Token       string `json:"token"`
	QR          string `json:"qr"`
	ExpiresAt   string `json:"expires_at"`
	AutoConfirm bool   `json:"auto_confirm"`
	Code        string `json:"code"`
	PeerID      string `json:"peer_id"`
	Error       string `json:"error"`
	InstanceID  string `json:"instance_id"`
}

func pairCall(ctx context.Context, verb string, args map[string]any) pairInfo {
	res, err := postTool(ctx, verb, args)
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder pair: %v", err)
	}
	if res.IsError {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder pair: %s", res.allText())
	}
	var info pairInfo
	if err := json.Unmarshal([]byte(res.firstText()), &info); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder pair: parse %s: %v", verb, err)
	}
	return info
}

// runPair is `spyder pair [--auto-confirm] [--json]`: mint a token, show it
// (QR + text), wait for the player, show the 6-digit code, take the
// operator's verdict (or auto-confirm), and report the binding.
func runPair(args []string) {
	pf, _, cancel := setupCommand("pair", args, nil, []string{"--auto-confirm", "--json"}, pairSession)
	cancel()
	ctx, stop := context.WithTimeout(context.Background(), pairSession)
	defer stop()
	auto, jsonMode := pf.bools["--auto-confirm"], pf.bools["--json"]
	emit := func(info pairInfo) {
		if jsonMode {
			b, _ := json.Marshal(info)
			fmt.Println(string(b))
		}
	}

	info := pairCall(ctx, "pair_player", map[string]any{"auto_confirm": auto})
	emit(info)
	if !jsonMode {
		fmt.Println("Scan this on the player, or give it the token below:")
		fmt.Print(info.QR)
		fmt.Println()
		fmt.Println(info.Token)
		fmt.Printf("\n(single use; expires %s)\nWaiting for the player...\n", info.ExpiresAt)
	}
	state := info.State
	for {
		info = pairCall(ctx, "pair_status", map[string]any{"pairing_id": info.ID, "after": state, "wait_ms": 10000})
		if info.State != state {
			emit(info)
		}
		state = info.State
		switch state {
		case "code":
			if !jsonMode {
				fmt.Printf("Confirmation code: %s\n", info.Code)
			}
			if info.AutoConfirm {
				continue
			}
			if !jsonMode {
				fmt.Print("Does the player show the same code? [y/N] ")
			}
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			ans := strings.ToLower(strings.TrimSpace(line))
			accept := ans == "y" || ans == "yes"
			pairCall(ctx, "pair_confirm", map[string]any{"pairing_id": info.ID, "accept": accept})
		case "paired":
			if !jsonMode {
				fmt.Printf("Paired: player %s is bound to this spyder (instance %s).\n", info.PeerID, info.InstanceID)
			}
			return
		case "rejected", "failed", "expired":
			msg := state
			if info.Error != "" {
				msg += ": " + info.Error
			}
			cliexit.Errorf(cliexit.ExitGeneric, "spyder pair: %s", msg)
		}
	}
}

// runPairings is `spyder pairings [--revoke PEER_ID] [--json]`.
func runPairings(args []string) {
	pf, ctx, cancel := setupCommand("pairings", args, []string{"--revoke"}, []string{"--json"}, 30*time.Second)
	defer cancel()
	if peer := pf.flags["--revoke"]; peer != "" {
		dispatchAndExit(ctx, "pairing_revoke", map[string]any{"peer_id": peer}, pf.bools["--json"], false)
		return
	}
	dispatchAndExit(ctx, "pairings", map[string]any{}, pf.bools["--json"], false)
}
