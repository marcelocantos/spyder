// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/listenaddr"
)

// runSpyderAddr runs launchd/run-spyder.sh --print-addr with SPYDER_ADDR
// set to addr, or removed when addr is nil.
func runSpyderAddr(t *testing.T, addr *string) string {
	t.Helper()
	cmd := exec.Command("sh", "launchd/run-spyder.sh", "--print-addr")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "SPYDER_ADDR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if addr != nil {
		cmd.Env = append(cmd.Env, "SPYDER_ADDR="+*addr)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run-spyder.sh --print-addr: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// 🎯T290: when the LaunchAgent plist leaves SPYDER_ADDR unset, the wrapper
// must still bind loopback, not every interface.
func TestRunSpyderScriptDefaultsToLoopback(t *testing.T) {
	got := runSpyderAddr(t, nil)
	if !listenaddr.IsLoopback(got) {
		t.Fatalf("run-spyder.sh defaults SPYDER_ADDR to %q, which is not loopback", got)
	}
	if want := "127.0.0.1:3030"; got != want {
		t.Fatalf("run-spyder.sh default SPYDER_ADDR = %q; want %q", got, want)
	}
}

// An explicit SPYDER_ADDR still wins, so a LAN bind stays possible when asked for.
func TestRunSpyderScriptKeepsExplicitAddr(t *testing.T) {
	lan := ":3030"
	if got := runSpyderAddr(t, &lan); got != lan {
		t.Fatalf("explicit SPYDER_ADDR=%q became %q", lan, got)
	}
}

// runSpyderToken runs launchd/run-spyder.sh with a stub `spyder` that
// reports whether SPYDER_PIGEON_RELAY_TOKEN is set (set but empty is its
// own answer) and a stub keychain tool that either prints keychainOut or
// fails. env adds to a clean environment. It returns what the stub binary
// saw, the launcher's stderr, and whether the keychain tool ran.
func runSpyderToken(t *testing.T, keychainOut string, keychainFails bool, env ...string) (seen, stderr string, keychainRan bool) {
	t.Helper()
	dir := t.TempDir()
	ranMarker := dir + "/keychain-ran"
	write := func(name, body string) string {
		p := dir + "/" + name
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	bin := write("spyder", `if [ "${SPYDER_PIGEON_RELAY_TOKEN+x}" != x ]; then echo unset
elif [ -z "$SPYDER_PIGEON_RELAY_TOKEN" ]; then echo empty
else echo "set:$SPYDER_PIGEON_RELAY_TOKEN"; fi
`)
	fail := "0"
	if keychainFails {
		fail = "44"
	}
	tool := write("keychain", "touch '"+ranMarker+"'\nprintf '%s' '"+keychainOut+"'\nexit "+fail+"\n")

	cmd := exec.Command("sh", "launchd/run-spyder.sh")
	cmd.Env = append([]string{"HOME=" + dir, "USER=tester", "SPYDER_BIN=" + bin, "SPYDER_KEYCHAIN_TOOL=" + tool}, env...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("run-spyder.sh: %v\n%s", err, errOut.String())
	}
	_, statErr := os.Stat(ranMarker)
	return strings.TrimSpace(out.String()), errOut.String(), statErr == nil
}

// The launcher loads the relay token from the keychain for the default
// relay, says which way the lookup went without ever printing the value,
// and on a failed lookup leaves the variable unset rather than exported
// empty (🎯T93.2).
func TestRunSpyderScriptRelayToken(t *testing.T) {
	const secret = "keychain-secret-for-test"

	t.Run("found", func(t *testing.T) {
		seen, stderr, _ := runSpyderToken(t, secret, false)
		if seen != "set:"+secret {
			t.Fatalf("spyder saw %q; want the keychain token", seen)
		}
		if !strings.Contains(stderr, "relay token loaded") {
			t.Errorf("launcher did not log that a token was found:\n%s", stderr)
		}
		if strings.Contains(stderr, secret) {
			t.Errorf("launcher logged the token:\n%s", stderr)
		}
	})

	for name, c := range map[string]struct {
		out   string
		fails bool
	}{
		"lookup fails":       {"", true},
		"lookup prints none": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			seen, stderr, _ := runSpyderToken(t, c.out, c.fails)
			if seen != "unset" {
				t.Fatalf("spyder saw %q after a failed lookup; want the variable unset (not exported empty)", seen)
			}
			if !strings.Contains(stderr, "NO relay token") {
				t.Errorf("launcher did not log the failed lookup:\n%s", stderr)
			}
		})
	}

	t.Run("a failed lookup does not pass on an inherited empty value", func(t *testing.T) {
		seen, _, _ := runSpyderToken(t, "", true, "SPYDER_PIGEON_RELAY_TOKEN=")
		if seen != "unset" {
			t.Fatalf("spyder saw %q; want unset", seen)
		}
	})

	for name, relay := range map[string]string{
		"another relay":   "https://relay.example.test",
		"pigeon disabled": "",
	} {
		t.Run("not loaded for "+name, func(t *testing.T) {
			seen, stderr, ran := runSpyderToken(t, secret, false, "SPYDER_PIGEON_RELAY="+relay)
			if seen != "unset" || ran {
				t.Fatalf("spyder saw %q, keychain consulted %v; the token must not be loaded for a non-default relay", seen, ran)
			}
			if !strings.Contains(stderr, "no relay token loaded") || strings.Contains(stderr, secret) {
				t.Errorf("unexpected launcher log:\n%s", stderr)
			}
		})
	}

	t.Run("the caller's own token is kept and the keychain is not consulted", func(t *testing.T) {
		seen, _, ran := runSpyderToken(t, secret, false, "SPYDER_PIGEON_RELAY_TOKEN=caller-token")
		if seen != "set:caller-token" || ran {
			t.Fatalf("spyder saw %q, keychain consulted %v", seen, ran)
		}
	})
}
