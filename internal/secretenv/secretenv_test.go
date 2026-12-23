// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package secretenv

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const testKey = "SPYDER_SECRETENV_TEST_VALUE"

// childEnviron runs `env` as a child that inherits this process's
// environment, as every exec.Command with a nil Env does.
func childEnviron(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("env").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestTakeReturnsTheValueAndChildrenDoNotInheritIt(t *testing.T) {
	t.Setenv(testKey, "a-throwaway-value")
	if !strings.Contains(childEnviron(t), testKey+"=a-throwaway-value") {
		t.Fatal("test setup: a child should inherit the variable before Take")
	}

	got, ok := Take(testKey)
	if !ok || got != "a-throwaway-value" {
		t.Fatalf("Take = %q, %v; want the value and true", got, ok)
	}
	if _, still := os.LookupEnv(testKey); still {
		t.Error("the variable is still set in this process after Take")
	}
	if strings.Contains(childEnviron(t), testKey) {
		t.Error("a spawned child inherited the variable after Take")
	}
}

func TestTakeUnsetAndEmpty(t *testing.T) {
	if v, ok := Take(testKey); ok || v != "" {
		t.Errorf("Take of an unset variable = %q, %v; want empty and false", v, ok)
	}
	t.Setenv(testKey, "")
	if v, ok := Take(testKey); !ok || v != "" {
		t.Errorf("Take of an empty variable = %q, %v; want empty and true", v, ok)
	}
	if _, still := os.LookupEnv(testKey); still {
		t.Error("an empty variable was left set")
	}
}
