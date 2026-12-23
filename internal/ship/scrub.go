// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package ship

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// minSecretLen is the shortest value scrubbed by exact match: shorter
// ones (a one-character password) would blank ordinary output.
const minSecretLen = 6

// secretValues lists every string that must not appear in output for the
// credentials a run injects: each value whole, and the forms a tool may
// print it in (a PEM line by line or as one unbroken body, a JSON string
// with its escapes). Longest first, so a whole value is replaced before
// its parts.
func secretValues(env *Envelope) []string {
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if len(v) >= minSecretLen && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	addPEM := func(pem string) {
		add(pem)
		var body strings.Builder
		for _, line := range strings.Split(strings.ReplaceAll(pem, "\r", ""), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "-----") {
				continue
			}
			add(line)
			body.WriteString(line)
		}
		add(body.String())
		// As a JSON string: newlines written as \n.
		if quoted, err := json.Marshal(pem); err == nil && len(quoted) > 2 {
			add(string(quoted[1 : len(quoted)-1]))
		}
	}
	if env == nil {
		return nil
	}
	add(env.MatchPassword)
	if env.ASC != nil {
		addPEM(env.ASC.P8)
	}
	if env.PlayUpload != nil {
		add(env.PlayUpload.Password)
	}
	if len(env.PlayServiceAccount) > 0 {
		add(string(env.PlayServiceAccount))
		var sa map[string]any
		if json.Unmarshal(env.PlayServiceAccount, &sa) == nil {
			if key, _ := sa["private_key"].(string); key != "" {
				addPEM(key)
			}
			if id, _ := sa["private_key_id"].(string); id != "" {
				add(id)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// scrubValues replaces every exact occurrence of a secret, then applies
// the pattern scrub for secrets the run did not inject itself.
func scrubValues(s string, secrets []string) string {
	for _, v := range secrets {
		s = strings.ReplaceAll(s, v, "[REDACTED]")
	}
	return ScrubSecrets(s)
}

// scrubWriter passes a child's output on with secrets removed. It holds an
// unfinished line back so a secret split across two writes is still
// caught, and lets it go after a pause so a prompt without a newline
// still shows.
type scrubWriter struct {
	mu      sync.Mutex
	out     io.Writer
	secrets []string
	held    []byte
	timer   *time.Timer
}

// promptPause is how long an unfinished line waits for its end.
const promptPause = 250 * time.Millisecond

func newScrubWriter(out io.Writer, secrets []string) *scrubWriter {
	return &scrubWriter{out: out, secrets: secrets}
}

func (w *scrubWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.held = append(w.held, p...)
	if i := strings.LastIndexByte(string(w.held), '\n'); i >= 0 {
		done := w.held[:i+1]
		rest := append([]byte(nil), w.held[i+1:]...)
		_, _ = io.WriteString(w.out, scrubValues(string(done), w.secrets))
		w.held = rest
	}
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if len(w.held) > 0 {
		w.timer = time.AfterFunc(promptPause, w.Flush)
	}
	return len(p), nil
}

// Flush writes whatever is held.
func (w *scrubWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.held) == 0 {
		return
	}
	_, _ = io.WriteString(w.out, scrubValues(string(w.held), w.secrets))
	w.held = nil
}

// shipTempPrefix names the private directories that hold a run's
// decrypted credentials.
const shipTempPrefix = "spyder-ship-"

// pidFile in a credential directory names the process that owns it.
const pidFile = "owner.pid"

// staleAfter is when a credential directory with no readable owner is
// taken for abandoned.
const staleAfter = 24 * time.Hour

// newShipTempDir makes a private directory for a run's credentials and
// marks it with this process, so a later run can tell a live run's
// directory from one a killed run left behind.
func newShipTempDir() (string, error) {
	dir, err := os.MkdirTemp("", shipTempPrefix+"*")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, pidFile), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// SweepStaleTemps removes credential directories whose run is gone: a run
// wipes its own on exit and on a signal, but not when it is killed
// outright or the machine loses power. It returns what it removed.
func SweepStaleTemps() []string {
	return sweepStaleTemps(os.TempDir(), time.Now())
}

func sweepStaleTemps(root string, now time.Time) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var removed []string
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), shipTempPrefix) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		fi, err := os.Lstat(dir)
		if err != nil || !fi.IsDir() {
			continue
		}
		// Only this user's directories: another account's are not ours to
		// judge or remove.
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
			continue
		}
		stale := false
		if raw, err := os.ReadFile(filepath.Join(dir, pidFile)); err == nil {
			pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
			stale = perr != nil || pid <= 0 || !processAlive(pid)
		} else {
			// A directory from before the marker: old enough means abandoned.
			stale = now.Sub(fi.ModTime()) > staleAfter
		}
		if stale && os.RemoveAll(dir) == nil {
			removed = append(removed, dir)
		}
	}
	return removed
}

// processAlive reports whether pid names a running process.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
