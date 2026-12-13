// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// ErrLogHistoryUnsupported says the device cannot give the app's past
// log lines by the app's own identity.
var ErrLogHistoryUnsupported = errors.New("this device cannot give an app's past log lines by its identity")

var packageUID = regexp.MustCompile(`^package:(\S+) uid:(\d+)`)

// AndroidAppLog returns the log lines the app wrote since since, read
// from the device's log history (logcat -d, never a live stream) and
// selected by the app's own uid, so every process of the app counts and
// nothing else does, whatever tag it logs under. At most max lines, the
// latest.
func AndroidAppLog(ctx context.Context, id, bundleID string, since time.Time, max int) ([]LogLine, error) {
	uid, err := androidAppUID(ctx, id, bundleID)
	if err != nil {
		return nil, err
	}
	start := fmt.Sprintf("%d.%03d", since.Unix(), since.Nanosecond()/int(time.Millisecond))
	raw, stderr, err := adbProbe(ctx, "-s", id, "logcat", "-d", "-v", "epoch", "-T", start, "--uid="+uid)
	if err != nil {
		msg := strings.ToLower(string(stderr) + " " + string(raw))
		if strings.Contains(msg, "unrecognized option") || strings.Contains(msg, "unknown option") || strings.Contains(msg, "invalid option") {
			return nil, ErrLogHistoryUnsupported
		}
		return nil, fmt.Errorf("adb logcat: %w: %s", err, truncate(string(stderr), 160))
	}
	dec := NewAndroidLogDecoder()
	var lines []LogLine
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var offset int64
	for sc.Scan() {
		text := sc.Text()
		offset += int64(len(text)) + 1
		if strings.HasPrefix(text, "--------- beginning of") || strings.TrimSpace(text) == "" {
			continue
		}
		ll := dec.Push(text, offset)
		if !ll.Timestamp.IsZero() && ll.Timestamp.Before(since) {
			continue
		}
		lines = append(lines, ll)
	}
	if max > 0 && len(lines) > max {
		lines = lines[len(lines)-max:]
	}
	return lines, nil
}

func androidAppUID(ctx context.Context, id, bundleID string) (string, error) {
	if !validPackageName(bundleID) {
		return "", fmt.Errorf("invalid bundle id %q", bundleID)
	}
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", "cmd", "package", "list", "packages", "-U", bundleID)
	if err != nil {
		return "", fmt.Errorf("adb: %w: %s", err, truncate(string(stderr), 160))
	}
	uid := ""
	for line := range strings.SplitSeq(string(out), "\n") {
		if m := packageUID.FindStringSubmatch(strings.TrimSpace(line)); m != nil && m[1] == bundleID {
			uid = m[2]
		}
	}
	if uid == "" {
		return "", fmt.Errorf("%s is not installed", bundleID)
	}
	return uid, nil
}
