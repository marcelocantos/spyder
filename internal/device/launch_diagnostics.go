// Copyright 2027 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"encoding/json"
	"slices"
	"strings"
)

const launchTokenName = "SPYDER_APP_CHANNEL_TOKEN"

// Scrub before truncating: a truncated echo could expose a key prefix.
// The launch key is literal hex in devicectl JSON, adb extras and simctl env.
func launchDiagnostics(args []string, output string) ([]string, string) {
	safe := args
	for i, arg := range args {
		var key string
		switch {
		case arg == "--environment-variables" && i+1 < len(args):
			var env map[string]string
			if json.Unmarshal([]byte(args[i+1]), &env) != nil {
				return []string{"[invalid launch environment]"}, "[invalid launch environment]"
			}
			key = env[launchTokenName]
		case arg == "--es" && i+2 < len(args) && args[i+1] == launchTokenName:
			key = args[i+2]
		default:
			var ok bool
			key, ok = strings.CutPrefix(arg, "SIMCTL_CHILD_"+launchTokenName+"=")
			if !ok {
				continue
			}
		}
		if key == "" {
			continue
		}
		safe = slices.Clone(safe)
		for j, s := range safe {
			safe[j] = strings.ReplaceAll(s, key, "[redacted]")
		}
		output = strings.ReplaceAll(output, key, "[redacted]")
	}
	return safe, output
}

// Preserve provider error types for retry and session invalidation decisions.
type launchError struct {
	error
	message string
}

func (e launchError) Error() string { return e.message }
func (e launchError) Unwrap() error { return e.error }
func scrubLaunchError(err error, key string) error {
	if err == nil || key == "" || !strings.Contains(err.Error(), key) {
		return err
	}
	return launchError{err, strings.ReplaceAll(err.Error(), key, "[redacted]")}
}
