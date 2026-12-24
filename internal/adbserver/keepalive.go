// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
)

// KeepaliveEnv is read by the adb server when it opens a TCP transport.
const KeepaliveEnv = "ADB_TCP_KEEPALIVE_INTERVAL"

// adb sets both the idle time before the first probe and the interval
// between unanswered probes to this many seconds. With TCP_KEEPCNT=10,
// a silent loss on an idle connection takes roughly 5 to 5.5 minutes
// to detect, depending on where it falls in the idle cycle.
// https://android.googlesource.com/platform/packages/modules/adb/+/refs/heads/android13-gsi/sysdeps_unix.cpp#23
const defaultKeepaliveSeconds = 30

// Any adb command can start the server, so pass the default to every
// child of Spyder. A caller can choose a different interval or set 0.
func init() { setKeepaliveDefault() }

func setKeepaliveDefault() {
	if os.Getenv(KeepaliveEnv) == "" {
		_ = os.Setenv(KeepaliveEnv, strconv.Itoa(defaultKeepaliveSeconds))
	}
}

// KeepaliveFault reports a server using adb's fast default or a shorter
// interval than Spyder's. An unreadable environment yields no diagnosis.
func KeepaliveFault(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	out, err := hostCommand(ctx, "ps", "eww", "-o", "command=", "-p", strconv.Itoa(pid))
	if err != nil {
		return ""
	}
	return keepaliveFault(string(out))
}

func warnKeepalive(ctx context.Context, addr string) {
	if fault := KeepaliveFault(ctx, serverPIDOf(addr)); fault != "" {
		slog.Warn("adb server: " + fault + "; run `adb kill-server` when no device is in use")
	}
}

func keepaliveFault(command string) string {
	words := strings.Fields(command)
	// Without PATH there is no evidence that ps exposed the environment.
	if !slices.ContainsFunc(words, func(w string) bool { return strings.HasPrefix(w, "PATH=") }) {
		return ""
	}
	interval := 1 // adb's default for a missing or invalid value
	for _, w := range words {
		if v, ok := strings.CutPrefix(w, KeepaliveEnv+"="); ok {
			if n, err := strconv.ParseInt(v, 10, 32); err == nil && n >= 0 {
				interval = int(n)
			}
			break
		}
	}
	if interval == 0 || interval >= defaultKeepaliveSeconds {
		return ""
	}
	return fmt.Sprintf("it probes idle wireless phones every %d s and can wake them; Spyder's default is %s=%d", interval, KeepaliveEnv, defaultKeepaliveSeconds)
}
