// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package wedge

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
)

// RecoveryCommand restarts usbmuxd: killing it makes launchd respawn it.
// It is the exact command the sudoers entry from `spyder doctor
// --install-sudoers` grants. It names a system program only root can
// replace; the grant used to name the bundled spyder-killusbmuxd helper
// in Homebrew's tree, which any process running as the user could
// overwrite and then run as root.
var RecoveryCommand = []string{"/usr/bin/killall", "usbmuxd"}

// NothingToKill reports whether killall's output says usbmuxd was not
// running. launchd starts it on the next access, so that is a success.
func NothingToKill(out []byte) bool {
	return strings.Contains(string(out), "No matching processes")
}

// AttemptRecovery invokes `sudo -n /usr/bin/killall usbmuxd` to restart usbmuxd.
// The `-n` flag makes sudo fail fast if no sudoers entry is in place
// instead of hanging on a password prompt the daemon can't satisfy.
//
// This is a single best-effort kill. It carries no throttle of its own:
// since 🎯T72.5 the monitor fires it at most once per wedge episode (see
// RunMonitor), and the operator-facing `spyder doctor --fix` is the
// supported path for a deliberate retry. Killing usbmuxd repeatedly while
// it stays wedged was found to be actively harmful — when the wedge is
// device-side it does nothing but churn — so the looping behaviour was
// removed.
//
// Outcomes are reported via slog: Info on success (usbmuxd was killed;
// launchd respawns it), Error on sudo-not-configured or helper failure.
func AttemptRecovery(ctx context.Context) error {
	return attemptRecovery(ctx, func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	})
}

// Host tests supply a command executor. They must never invoke privileged USB
// recovery merely to discover whether the developer configured passwordless sudo.
func attemptRecovery(ctx context.Context, run func(context.Context, string, ...string) ([]byte, error)) error {
	command := strings.Join(RecoveryCommand, " ")
	out, runErr := run(ctx, "sudo", append([]string{"-n"}, RecoveryCommand...)...)
	trimmed := strings.TrimSpace(string(out))
	if runErr != nil && !NothingToKill(out) {
		slog.Error("wedge: auto-recovery failed; if sudo asked for a password, run `spyder doctor --install-sudoers` once (an entry from an older spyder names the spyder-killusbmuxd helper and no longer applies)",
			"command", command,
			"error", runErr.Error(),
			"output", trimmed)
		return fmt.Errorf("sudo -n %s: %w", command, runErr)
	}
	slog.Info("wedge: auto-recovery invoked",
		"command", command, "output", trimmed)
	return nil
}
