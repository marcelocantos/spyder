// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package logcatbuf keeps lab Android devices' logcat buffers large
// (🎯T284). The default main buffer on some builds is 256 KiB, which noisy
// system services fill in about a minute, so a player's per-second lines
// and an app's crash context roll away before anyone reads them.
//
// `logcat -G` lasts until the device reboots, and user builds refuse
// `setprop persist.logd.size` from the shell, so the size is applied once
// per boot: the kernel's boot id changes on every reboot.
package logcatbuf

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultBytes is the buffer size spyder asks for.
const DefaultBytes int64 = 16 << 20

// Adb runs `adb <args...>` and returns its stdout.
type Adb func(ctx context.Context, args ...string) ([]byte, error)

// Status is what spyder did to one device's buffers on its current boot.
type Status struct {
	// WantBytes is the size asked for; SizeBytes the main buffer's size
	// afterwards. A build may cap it lower (Samsung: 5 MiB).
	WantBytes int64 `json:"want_bytes"`
	SizeBytes int64 `json:"size_bytes"`
	// Changed is true when spyder grew the buffer on this boot.
	Changed bool `json:"changed"`
	// Persisted is true when persist.logd.size took, so it survives a
	// reboot by itself; user builds refuse it and spyder re-applies.
	Persisted bool      `json:"persisted"`
	Note      string    `json:"note,omitempty"`
	Error     string    `json:"error,omitempty"`
	BootID    string    `json:"boot_id"`
	AppliedAt time.Time `json:"applied_at"`
}

// bootIDCmd prints an id that changes on every boot.
const bootIDCmd = "cat /proc/sys/kernel/random/boot_id"

// BootID returns the device's current boot id.
func BootID(ctx context.Context, adb Adb, serial string) (string, error) {
	out, err := adb(ctx, "-s", serial, "shell", bootIDCmd)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", fmt.Errorf("empty boot id")
	}
	return id, nil
}

// Apply grows the device's logcat buffers to want (never shrinks them) and
// reports the main buffer's size afterwards. bootID is recorded as given.
func Apply(ctx context.Context, adb Adb, serial, bootID string, want int64, now time.Time) Status {
	st := Status{WantBytes: want, BootID: bootID, AppliedAt: now}
	size, err := mainSize(ctx, adb, serial)
	if err != nil {
		st.Error = "reading the buffer size: " + err.Error()
		return st
	}
	st.SizeBytes = size
	if size >= want {
		return st
	}
	arg := SizeArg(want)
	out, err := adb(ctx, "-s", serial, "logcat", "-G", arg)
	if err != nil {
		st.Error = "logcat -G " + arg + ": " + firstLine(err.Error())
		return st
	}
	after, err := mainSize(ctx, adb, serial)
	if err != nil {
		st.Error = "reading the buffer size after logcat -G: " + err.Error()
		return st
	}
	st.SizeBytes, st.Changed = after, after > size
	if after < want {
		// Some builds cap the size (Samsung: 5 MiB) and say so only on
		// stderr ("MAX log buffer size is 5 MiB. So set it to 5 MiB").
		st.Note = fmt.Sprintf("the build caps the main buffer at %s", SizeArg(after))
		if msg := strings.TrimSpace(string(out)); msg != "" {
			st.Note += ": " + firstLine(msg)
		}
	}
	// Best effort: user builds refuse this from the shell.
	if _, err := adb(ctx, "-s", serial, "shell", "setprop persist.logd.size "+arg); err == nil {
		got, _ := adb(ctx, "-s", serial, "shell", "getprop persist.logd.size")
		st.Persisted = strings.TrimSpace(string(got)) == arg
	}
	return st
}

// SizeArg formats n bytes for logcat -G ("16M", "512K").
func SizeArg(n int64) string {
	switch {
	case n%(1<<20) == 0:
		return strconv.FormatInt(n>>20, 10) + "M"
	case n%(1<<10) == 0:
		return strconv.FormatInt(n>>10, 10) + "K"
	}
	return strconv.FormatInt(n, 10)
}

// ParseSize parses a size such as "16M", "512K" or "4194304".
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "M"):
		mult, s = 1<<20, strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		mult, s = 1<<10, strings.TrimSuffix(s, "K")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("want a size such as 16M, got %q", s)
	}
	return n * mult, nil
}

func mainSize(ctx context.Context, adb Adb, serial string) (int64, error) {
	out, err := adb(ctx, "-s", serial, "logcat", "-b", "main", "-g")
	if err != nil {
		return 0, err
	}
	return ParseMainSize(string(out))
}

var ringRe = regexp.MustCompile(`main: ring buffer is ([0-9.]+)\s*([KMG]?i?B|[KMG]b)`)

// ParseMainSize reads the main buffer's size from `logcat -g` output:
// "main: ring buffer is 16 MiB (5 MiB consumed, …)", or on older builds
// "main: ring buffer is 256Kb (…)".
func ParseMainSize(out string) (int64, error) {
	m := ringRe.FindStringSubmatch(out)
	if m == nil {
		return 0, fmt.Errorf("no main buffer size in %q", firstLine(out))
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, err
	}
	unit := map[byte]float64{'B': 1, 'K': 1 << 10, 'M': 1 << 20, 'G': 1 << 30}[m[2][0]]
	return int64(v * unit), nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}
