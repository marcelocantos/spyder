// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/paths"
)

// The local-auth credential goes to a daemon on this machine only
// (🎯T286).
func TestLocalAuthHeaderOnlyForThisMachine(t *testing.T) {
	t.Setenv(paths.DataDirEnv, t.TempDir())
	cred, err := localauth.Ensure(localauth.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		url  string
		send bool
	}{
		{"http://127.0.0.1:3030", true},
		{"http://localhost:3030", true},
		{"http://[::1]:3131", true},
		{"http://lab.example:3030", false},
		{"http://192.168.1.20:3030", false},
	} {
		t.Setenv(daemonURLEnv, tc.url)
		hdr, _ := localAuthHeader()
		got := hdr.Get(localauth.Header)
		if (got == cred) != tc.send || (!tc.send && got != "") {
			t.Errorf("%s: header %q, want sent=%v", tc.url, got, tc.send)
		}
	}
}

// fakePairDaemon answers pair_confirm: a code in wrong gets the backend's
// retryable refusal, any other code is accepted. It records each call.
type fakePairDaemon struct {
	mu    sync.Mutex
	calls []map[string]any
	wrong map[string]bool
	final bool // refuse wrong codes without attempts left
}

func (f *fakePairDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var args map[string]any
	_ = json.NewDecoder(r.Body).Decode(&args)
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	text, isErr := `{"pairing_id":"p-x","state":"code"}`, false
	if code, _ := args["code"].(string); f.wrong[code] {
		text, isErr = "the code does not match the player's (2 attempt(s) left)", true
		if f.final {
			text = "the code does not match the player's; 3 wrong codes, so the pairing is rejected"
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isErr,
	})
}

func runConfirm(t *testing.T, f *fakePairDaemon, input string) []map[string]any {
	t.Helper()
	ts := httptest.NewServer(f)
	defer ts.Close()
	t.Setenv(daemonURLEnv, ts.URL)
	confirmPairCode(context.Background(), bufio.NewReader(strings.NewReader(input)), "p-x", true)
	return f.calls
}

func TestConfirmPairCodeSendsTheTypedCode(t *testing.T) {
	calls := runConfirm(t, &fakePairDaemon{wrong: map[string]bool{"111111": true}}, "111111\n 222 222 \n")
	if len(calls) != 2 || calls[0]["code"] != "111111" || calls[1]["code"] != "222 222" {
		t.Fatalf("pair_confirm calls %v; want the wrong code, then the retry", calls)
	}
	for _, c := range calls {
		if _, ok := c["accept"]; ok {
			t.Fatalf("a code confirm also sent accept: %v", c)
		}
	}
}

func TestConfirmPairCodeStopsWhenNoAttemptsAreLeft(t *testing.T) {
	calls := runConfirm(t, &fakePairDaemon{wrong: map[string]bool{"111111": true}, final: true}, "111111\n222222\n")
	if len(calls) != 1 {
		t.Fatalf("pair_confirm calls %v; want one, then stop", calls)
	}
}

func TestConfirmPairCodeEmptyRejects(t *testing.T) {
	for _, input := range []string{"\n", "n\n", ""} {
		calls := runConfirm(t, &fakePairDaemon{}, input)
		if len(calls) != 1 || calls[0]["accept"] != false || calls[0]["code"] != nil {
			t.Fatalf("input %q: pair_confirm calls %v; want one reject", input, calls)
		}
	}
}
