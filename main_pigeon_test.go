// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/pigeonback"
)

func TestParsePigeonFlags(t *testing.T) {
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	cases := []struct {
		name     string
		args     []string
		env      map[string]string
		rest     []string
		relay    string
		ca       string
		token    string
		parseErr bool
	}{
		{name: "default", args: []string{"--addr", ":3131"}, rest: []string{"--addr", ":3131"}, relay: pigeonback.DefaultRelayURL},
		{name: "env", env: map[string]string{pigeonRelayEnv: "https://r.example", pigeonRelayCAEnv: "/ca.pem"}, relay: "https://r.example", ca: "/ca.pem"},
		{name: "env empty disables", env: map[string]string{pigeonRelayEnv: ""}, relay: ""},
		{name: "flag wins", args: []string{"--pigeon-relay", "https://f.example", "--addr", ":1"}, env: map[string]string{pigeonRelayEnv: "https://r.example"}, rest: []string{"--addr", ":1"}, relay: "https://f.example"},
		{name: "flag empty disables", args: []string{"--pigeon-relay", ""}, relay: ""},
		{name: "ca flag", args: []string{"--pigeon-relay-ca", "/x.pem"}, relay: pigeonback.DefaultRelayURL, ca: "/x.pem"},
		{name: "token from env only", args: []string{"--addr", ":1"}, env: map[string]string{pigeonRelayTokenEnv: "t0k"}, rest: []string{"--addr", ":1"}, relay: pigeonback.DefaultRelayURL, token: "t0k"},
		{name: "missing value", args: []string{"--pigeon-relay"}, parseErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rest, cfg, err := parsePigeonFlags(tc.args, env(tc.env))
			if tc.parseErr {
				if err == nil {
					t.Fatal("want error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rest, tc.rest) || cfg.relay != tc.relay || cfg.ca != tc.ca || cfg.token != tc.token {
				t.Fatalf("rest=%q cfg=%+v", rest, cfg)
			}
		})
	}
}

// Secrets read from the environment are unset at read: `spyder serve`
// starts adb, xcrun, fastlane and the owner's own commands, and each would
// inherit the relay token. A spawned child must not see it, and the
// ordinary settings stay in place.
func TestServeEnvTakesTheRelayToken(t *testing.T) {
	t.Setenv(pigeonRelayTokenEnv, "child-must-not-see-this")
	t.Setenv(pigeonRelayEnv, "https://relay.example.test")

	_, cfg, err := parsePigeonFlags(nil, serveEnv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.token != "child-must-not-see-this" || cfg.relay != "https://relay.example.test" {
		t.Fatalf("config = %+v; want the token and the relay read", cfg)
	}

	out, err := exec.Command("env").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), pigeonRelayTokenEnv) || strings.Contains(string(out), "child-must-not-see-this") {
		// Never print the child's environment: it may hold the token.
		t.Errorf("a child process inherited the relay token (variable present: %t, value present: %t)",
			strings.Contains(string(out), pigeonRelayTokenEnv),
			strings.Contains(string(out), "child-must-not-see-this"))
	}
	if !strings.Contains(string(out), pigeonRelayEnv+"=") {
		t.Errorf("the relay setting should stay in the environment, not be taken with the secret")
	}
}
