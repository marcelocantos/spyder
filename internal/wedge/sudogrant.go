// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package wedge

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// SudoersFile is where `spyder doctor --install-sudoers` writes its grant,
// then and now.
const SudoersFile = "/etc/sudoers.d/spyder-killusbmuxd"

// InstallSudoersCommand is the owner's one-time step that replaces an old
// grant with the current one.
const InstallSudoersCommand = "spyder doctor --install-sudoers"

// legacyHelperName is the helper an older spyder's grant named. It lived
// in Homebrew's tree, which the user can write, so the grant let any
// process running as the user become root.
const legacyHelperName = "spyder-killusbmuxd"

// LegacyHelperPaths are where an older spyder's grant named the helper.
// The grant is dangerous whether or not the file is still there: whoever
// can create it there runs it as root.
var LegacyHelperPaths = []string{
	"/opt/homebrew/bin/" + legacyHelperName,
	"/usr/local/bin/" + legacyHelperName,
}

// GrantState says what the probe could tell about one grant.
type GrantState string

const (
	GrantPresent GrantState = "present"
	GrantAbsent  GrantState = "absent"
	GrantUnknown GrantState = "unknown"
)

// SudoGrants is what spyder knows about its passwordless sudo grants.
type SudoGrants struct {
	// LegacyHelper is a grant for the old, user-replaceable helper.
	LegacyHelper     GrantState `json:"legacy_helper_grant"`
	LegacyHelperPath string     `json:"legacy_helper_path,omitempty"`
	// Recovery is the grant for RecoveryCommand.
	Recovery GrantState `json:"recovery_grant"`
	// Source says how it was found out.
	Source    string    `json:"source"`
	CheckedAt time.Time `json:"checked_at"`
}

// Problems are the findings the owner must act on, each ending with what
// to run. Empty when both grants are as they should be.
func (g SudoGrants) Problems() []string {
	var out []string
	switch g.LegacyHelper {
	case GrantPresent:
		path := g.LegacyHelperPath
		if path == "" {
			path = "the " + legacyHelperName + " helper"
		}
		out = append(out, "a passwordless sudo grant from an older spyder names "+path+
			", which your account can replace: any process running as you can become root. Run `"+InstallSudoersCommand+"` once (one sudo prompt) to replace it")
	case GrantUnknown:
		if g.Recovery != GrantPresent {
			out = append(out, "spyder cannot tell whether a passwordless sudo grant from an older spyder (for the "+legacyHelperName+
				" helper, which lets any process running as you become root) is still in place. If you ever ran `spyder doctor --install-sudoers` before, run `"+InstallSudoersCommand+"` once to replace it")
		}
	}
	switch g.Recovery {
	case GrantAbsent:
		out = append(out, "no passwordless sudo grant for `"+strings.Join(RecoveryCommand, " ")+
			"`: `spyder doctor --fix` asks for a password and the daemon cannot restart usbmuxd by itself. Run `"+InstallSudoersCommand+"` once")
	case GrantUnknown:
		if g.LegacyHelper != GrantUnknown {
			out = append(out, "spyder cannot tell whether the passwordless sudo grant for `"+strings.Join(RecoveryCommand, " ")+
				"` is in place; `"+InstallSudoersCommand+"` installs it")
		}
	}
	return out
}

// SudoRunner runs sudo with args and returns its combined output.
type SudoRunner func(ctx context.Context, args ...string) ([]byte, error)

// SudoProbe is what ProbeSudoGrants reads the system with. Tests fill it
// in; RealSudoProbe is the system.
type SudoProbe struct {
	ReadFile func(string) ([]byte, error)
	Sudo     SudoRunner
	// HelperPaths are the legacy paths to ask sudo about.
	HelperPaths []string
}

// RealSudoProbe reads the sudoers file and asks `sudo -n -l`, which lists
// what is allowed without running anything and never prompts.
func RealSudoProbe() SudoProbe {
	paths := append([]string(nil), LegacyHelperPaths...)
	if exe, err := os.Executable(); err == nil {
		paths = append(paths, filepath.Join(filepath.Dir(exe), legacyHelperName))
	}
	return SudoProbe{
		ReadFile: os.ReadFile,
		Sudo: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "sudo", args...).CombinedOutput()
		},
		HelperPaths: paths,
	}
}

// ProbeSudoGrants finds out which grants are in place: from the sudoers
// file when it can be read, else from `sudo -n -l`, else per command with
// `sudo -n -l <command>`. It never runs a granted command.
func ProbeSudoGrants(ctx context.Context, p SudoProbe) SudoGrants {
	g := SudoGrants{LegacyHelper: GrantUnknown, Recovery: GrantUnknown, CheckedAt: time.Now()}
	recovery := strings.Join(RecoveryCommand, " ")

	if data, err := p.ReadFile(SudoersFile); err == nil {
		g.Source = SudoersFile
		g.LegacyHelper, g.Recovery = GrantAbsent, GrantAbsent
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if path := legacyPathIn(line); path != "" {
				g.LegacyHelper, g.LegacyHelperPath = GrantPresent, path
			}
			if strings.Contains(line, recovery) {
				g.Recovery = GrantPresent
			}
		}
		return g
	} else if errors.Is(err, os.ErrNotExist) {
		// No file from spyder: neither grant is there (another sudoers
		// file could still grant the recovery command, so ask sudo).
		g.LegacyHelper = GrantAbsent
		g.Source = SudoersFile + " (absent)"
	}
	if p.Sudo == nil {
		return g
	}

	// The whole list: allowed without a password when the user has any
	// NOPASSWD entry, which both grants are.
	if out, err := p.Sudo(ctx, "-n", "-l"); err == nil {
		g.Source = "sudo -n -l"
		g.Recovery = GrantAbsent
		if g.LegacyHelper == GrantUnknown {
			g.LegacyHelper = GrantAbsent
		}
		for _, line := range strings.Split(string(out), "\n") {
			if path := legacyPathIn(line); path != "" {
				g.LegacyHelper, g.LegacyHelperPath = GrantPresent, path
			}
			if strings.Contains(line, recovery) {
				g.Recovery = GrantPresent
			}
		}
		return g
	}

	// One command at a time: exit 0 means allowed, a silent exit 1 means
	// not allowed, and anything else (a password is required, the command
	// is not there) says nothing.
	ask := func(args ...string) GrantState {
		out, err := p.Sudo(ctx, append([]string{"-n", "-l"}, args...)...)
		if err == nil {
			return GrantPresent
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && strings.TrimSpace(string(out)) == "" {
			return GrantAbsent
		}
		return GrantUnknown
	}
	g.Source = "sudo -n -l <command>"
	g.Recovery = ask(RecoveryCommand...)
	if g.LegacyHelper == GrantUnknown {
		states := map[GrantState]bool{}
		for _, path := range p.HelperPaths {
			s := ask(path)
			if s == GrantPresent {
				g.LegacyHelper, g.LegacyHelperPath = GrantPresent, path
				return g
			}
			states[s] = true
		}
		if len(p.HelperPaths) > 0 && !states[GrantUnknown] {
			g.LegacyHelper = GrantAbsent
		}
	}
	return g
}

// legacyPathIn returns the helper path a sudoers or `sudo -l` line grants,
// or "".
func legacyPathIn(line string) string {
	for _, f := range strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' || r == ':' || r == '=' }) {
		if strings.HasPrefix(f, "/") && strings.HasSuffix(f, "/"+legacyHelperName) {
			return f
		}
	}
	return ""
}

var (
	sudoGrantsMu   sync.Mutex
	lastSudoGrants *SudoGrants
)

// RecordSudoGrants keeps the latest probe for the health surface.
func RecordSudoGrants(g SudoGrants) {
	sudoGrantsMu.Lock()
	defer sudoGrantsMu.Unlock()
	lastSudoGrants = &g
}

// LastSudoGrants is the latest probe, or nil before the first.
func LastSudoGrants() *SudoGrants {
	sudoGrantsMu.Lock()
	defer sudoGrantsMu.Unlock()
	if lastSudoGrants == nil {
		return nil
	}
	g := *lastSudoGrants
	return &g
}
