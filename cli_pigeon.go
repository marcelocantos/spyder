// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/cliexit"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/pigeonback"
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
	return pairCallHeader(ctx, verb, args, nil)
}

func pairCallHeader(ctx context.Context, verb string, args map[string]any, hdr http.Header) pairInfo {
	res, err := postToolHeader(ctx, verb, args, hdr)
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
// (QR + text), wait for the player, ask the operator for the 6-digit code
// the player shows (or auto-confirm), and report the binding.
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

	var hdr http.Header
	if auto {
		// postToolHeader sends the credential; say now why it cannot.
		if _, err := localAuthHeader(); err != nil {
			fmt.Fprintf(os.Stderr, "spyder pair: %v; auto_confirm will be refused\n", err)
		}
	}
	info := pairCallHeader(ctx, "pair_player", map[string]any{"auto_confirm": auto}, hdr)
	emit(info)
	if !jsonMode {
		fmt.Println("Scan this on the player, or give it the token below:")
		fmt.Print(info.QR)
		fmt.Println()
		fmt.Println(info.Token)
		fmt.Printf("\n(single use; expires %s)\nWaiting for the player...\n", info.ExpiresAt)
	}
	state := info.State
	stdin := bufio.NewReader(os.Stdin)
	for {
		info = pairCall(ctx, "pair_status", map[string]any{"pairing_id": info.ID, "after": state, "wait_ms": 10000})
		if info.State != state {
			emit(info)
		}
		state = info.State
		switch state {
		case "code":
			if info.AutoConfirm {
				if !jsonMode {
					fmt.Printf("Confirmation code: %s\n", info.Code)
				}
				continue
			}
			confirmPairCode(ctx, stdin, info.ID, jsonMode)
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

// confirmPairCode asks the operator for the code the player shows and
// passes it to pair_confirm (🎯T286: spyder does not reveal the code, so
// the operator must hold the player). An empty answer, "n" or end of input
// rejects the pairing. A wrong code is reported and asked for again while
// the pairing still awaits a decision.
func confirmPairCode(ctx context.Context, stdin *bufio.Reader, id string, jsonMode bool) {
	for {
		if !jsonMode {
			fmt.Print("Type the 6-digit code the player shows (empty to reject): ")
		}
		line, _ := stdin.ReadString('\n')
		code := strings.TrimSpace(line)
		switch strings.ToLower(code) {
		case "", "n", "no":
			pairCall(ctx, "pair_confirm", map[string]any{"pairing_id": id, "accept": false})
			return
		}
		res, err := postTool(ctx, "pair_confirm", map[string]any{"pairing_id": id, "code": code})
		if err != nil {
			cliexit.Errorf(daemonExitCode(err), "spyder pair: %v", err)
		}
		if !res.IsError {
			return
		}
		msg := res.allText()
		fmt.Fprintf(os.Stderr, "spyder pair: %s\n", msg)
		if !strings.Contains(msg, pigeonback.CodeAttemptsLeft) {
			return // rejected after too many wrong codes, or no longer awaiting a code; runPair reports the outcome
		}
	}
}

// localAuthHeader carries the daemon's local-auth credential, which
// proves the caller runs as the daemon's owner (🎯T286): every CLI call
// sends it, so the verbs kept for the owner work from the shell. It is
// sent only to a daemon on this machine: the file belongs to the local
// daemon, and a remote one (SPYDER_DAEMON_URL) must not learn it. The
// error says why there is no header.
func localAuthHeader() (http.Header, error) {
	u, err := url.Parse(daemonBaseURL())
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("not sending the local-auth credential to %s (not this machine)", u.Host)
	}
	cred, err := localauth.Read(localauth.Path())
	if err != nil {
		return nil, fmt.Errorf("cannot read the local-auth credential (%v)", err)
	}
	return http.Header{localauth.Header: []string{cred}}, nil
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
