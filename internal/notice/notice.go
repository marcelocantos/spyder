// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package notice delivers one keyed operator notice. The preferred
// sink is the standalone jevons binary:
//
//	jevons notify raise --source spyder --key KEY --title TITLE [--body BODY] [--action HTTPS_URL] [--severity info|warning|critical] [--run COMMAND]...
//	jevons notify clear --source spyder --key KEY
//
// Raise upserts the row and clear is idempotent. A missing executable
// or a refusal is logged and does not fail the caller; the same notice
// then goes to Fallback, normally a macOS banner. The child keeps the
// process environment and, when JEVONS_HOME is unset, the standalone
// service home if that directory exists.
package notice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Source is the identity Spyder puts on every notice it raises.
const Source = "spyder"

// Severities the jevons CLI accepts. Warning is the CLI default.
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Notice is one keyed item. Key is stable for the incident
// (device:<id>/approval or device:<id>/ready). Title names the device.
// Body is the one instruction. Action is an HTTPS link, never a shell
// command; a non-HTTPS action is omitted rather than refused by the CLI.
// Run holds commands the owner is asked to run: a jevons with --run puts a
// button under the notice. Body must still say them, for the banner and an
// older jevons. Quote any name in them with ShellQuote.
type Notice struct {
	Key      string
	Title    string
	Body     string
	Action   string
	Severity string
	Run      []string
}

// ShellQuote makes s one literal word to a shell.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Sink raises and clears keyed notices.
type Sink interface {
	Raise(Notice) error
	Clear(key string) error
}

// Banner is the macOS fallback. Notify and ClearFn are the existing
// banner functions; this package does not import the health model.
type Banner struct {
	Notify  func(key, title, message string) error
	ClearFn func(key string) error
}

// Raise posts or replaces the banner for n.Key.
func (b Banner) Raise(n Notice) error {
	if b.Notify == nil {
		return errors.New("banner notifier is not configured")
	}
	message := n.Title
	if n.Body != "" && n.Body != n.Title {
		message += "\n" + n.Body
	}
	if httpsAction(n.Action) && !strings.Contains(message, n.Action) {
		message += "\n" + n.Action
	}
	return b.Notify(n.Key, "spyder", message)
}

// Clear dismisses the banner for key.
func (b Banner) Clear(key string) error {
	if b.ClearFn == nil {
		return nil
	}
	return b.ClearFn(key)
}

// Jevons calls `notify raise|clear` on the standalone binary when that
// subcommand exists, otherwise on `jevons`. LookPath and Run are seams;
// production leaves them nil. A binary that does not implement notify is
// treated as absent. A later raise that reports an unknown subcommand
// disables the sink for this process. Any other refusal is logged and
// the call still returns nil.
type Jevons struct {
	LookPath func(string) (string, error)
	Run      func(name string, args ...string) ([]byte, error)
	Warn     func(msg string, args ...any)
	Fallback Sink

	mu          sync.Mutex
	probed      bool
	present     bool
	bin         string
	disabled    bool
	notedAbsent bool
}

// Raise upserts the keyed notice. A missing CLI or a refusal logs and
// returns nil so supervision continues.
func (j *Jevons) Raise(n Notice) error {
	if !j.available() {
		return j.fallbackRaise(n)
	}
	args := []string{"notify", "raise", "--source", Source, "--key", n.Key, "--title", n.Title}
	if n.Body != "" {
		args = append(args, "--body", n.Body)
	}
	if httpsAction(n.Action) {
		args = append(args, "--action", n.Action)
	}
	if n.Severity != "" {
		args = append(args, "--severity", n.Severity)
	}
	buttons := len(n.Run) > 0 && j.runnable()
	plain := args
	if buttons {
		args = slices.Clone(args)
		for _, c := range n.Run {
			args = append(args, "--run", c)
		}
	}
	out, err := j.run(j.binPath(), args...)
	if err != nil && buttons && refusedCommand(out) {
		// The card matters more than its button: the body says the command.
		j.warn("jevons notify refused the command; raising without it", "key", n.Key, "error", refusalText(out, err))
		out, err = j.run(j.binPath(), plain...)
	}
	if err == nil {
		// A raise that left a command out says so and still succeeds.
		if said := strings.TrimSpace(string(out)); strings.Contains(said, "WARNING") {
			j.warn("jevons notify raised with a warning", "key", n.Key, "warning", said)
		}
		return nil
	}
	if j.unknown(out, err) {
		j.disable()
	}
	j.warn("jevons notify refused", "op", "raise", "key", n.Key, "error", refusalText(out, err))
	return j.bannerRaise(n)
}

// Clear marks the keyed notice cleared. A missing CLI or a refusal logs
// and returns nil.
func (j *Jevons) Clear(key string) error {
	if !j.available() {
		return j.fallbackClear(key)
	}
	out, err := j.run(j.binPath(), "notify", "clear", "--source", Source, "--key", key)
	if err == nil {
		return nil
	}
	if j.unknown(out, err) {
		j.disable()
	}
	j.warn("jevons notify refused", "op", "clear", "key", key, "error", refusalText(out, err))
	return j.bannerClear(key)
}

func (j *Jevons) available() bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.probed {
		j.bin, j.present = j.probe()
		j.probed = true
	}
	return j.present && !j.disabled && j.bin != ""
}

func (j *Jevons) probe() (string, bool) {
	for _, name := range []string{"jevons-standalone", "jevons"} {
		path, err := j.look(name)
		if err != nil || path == "" {
			continue
		}
		out, err := j.run(path, "notify")
		text := string(out)
		if strings.Contains(text, "unknown subcommand") {
			continue
		}
		if err == nil || strings.Contains(text, "raise") {
			return path, true
		}
	}
	return "", false
}

// runnable says the installed jevons takes --run. Asked each time, so a
// newer one installed under a running spyder is used.
func (j *Jevons) runnable() bool {
	out, _ := j.run(j.binPath(), "notify", "raise", "-h")
	return strings.Contains(string(out), "-run value")
}

// refusedCommand says jevons stated that it will not take the command: the
// service's words, or those of a jevons put back to one without --run since
// runnable asked. After a timeout or any other failure the raise may have
// landed, and a second one without the command would take its button away.
func refusedCommand(out []byte) bool {
	text := string(out)
	return strings.Contains(text, "refused the command") || strings.Contains(text, "flag provided but not defined: -run")
}

func (j *Jevons) unknown(out []byte, err error) bool {
	return err != nil && strings.Contains(string(out), "unknown subcommand")
}

func (j *Jevons) disable() {
	j.mu.Lock()
	j.disabled = true
	j.mu.Unlock()
}

func (j *Jevons) binPath() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.bin
}

func (j *Jevons) look(name string) (string, error) {
	if j != nil && j.LookPath != nil {
		return j.LookPath(name)
	}
	return exec.LookPath(name)
}

// noticeRunBudget is how long a jevons notify subprocess may run.
// Tests shorten it. A hung binary must not keep the caller waiting.
var noticeRunBudget = 5 * time.Second

func (j *Jevons) run(name string, args ...string) ([]byte, error) {
	if j != nil && j.Run != nil {
		return j.Run(name, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), noticeRunBudget)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = withServiceHome(os.Environ())
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return out, fmt.Errorf("jevons notify timed out after %s: %w", noticeRunBudget, err)
	}
	return out, err
}

func (j *Jevons) warn(msg string, args ...any) {
	if j != nil && j.Warn != nil {
		j.Warn(msg, args...)
		return
	}
	slog.Warn(msg, args...)
}

func (j *Jevons) fallbackRaise(n Notice) error {
	j.noteUnavailable(n.Key)
	return j.bannerRaise(n)
}

func (j *Jevons) fallbackClear(key string) error {
	j.noteUnavailable(key)
	return j.bannerClear(key)
}

func (j *Jevons) bannerRaise(n Notice) error {
	if j != nil && j.Fallback != nil {
		if err := j.Fallback.Raise(n); err != nil {
			j.warn("notice fallback", "key", n.Key, "error", err)
		}
	}
	return nil
}

func (j *Jevons) bannerClear(key string) error {
	if j != nil && j.Fallback != nil {
		if err := j.Fallback.Clear(key); err != nil {
			j.warn("notice fallback", "key", key, "error", err)
		}
	}
	return nil
}

func (j *Jevons) noteUnavailable(key string) {
	if j == nil {
		return
	}
	j.mu.Lock()
	already := j.notedAbsent
	j.notedAbsent = true
	j.mu.Unlock()
	if already {
		return
	}
	j.warn("jevons notify unavailable; using fallback", "key", key)
}

func refusalText(out []byte, err error) string {
	msg := strings.TrimSpace(string(out))
	if msg == "" && err != nil {
		return err.Error()
	}
	return msg
}

func httpsAction(action string) bool {
	return strings.HasPrefix(action, "https://") && !strings.ContainsAny(action, " \\")
}

// serviceHome is the standalone service data directory. Tests replace it.
var serviceHome = func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, ".local", "share", "jevons-standalone")
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// withServiceHome keeps an explicit JEVONS_HOME and otherwise appends the
// standalone service home when that directory exists.
func withServiceHome(env []string) []string {
	for _, entry := range env {
		if strings.HasPrefix(entry, "JEVONS_HOME=") && len(entry) > len("JEVONS_HOME=") {
			return env
		}
	}
	home := serviceHome()
	if home == "" {
		return env
	}
	out := make([]string, len(env)+1)
	copy(out, env)
	out[len(env)] = "JEVONS_HOME=" + home
	return out
}
