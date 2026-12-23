// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// The owner gate: reaching the daemon's port is not the same as being its
// owner. Apps on an Android device behind `adb reverse`, emulator guests
// (10.0.2.2), sandboxed apps and other accounts on this Mac can all reach
// a loopback port. A verb that runs a host program, reads or writes a
// host file the caller names, puts an app on a device, or writes into an
// agent's thread therefore asks for the daemon's local credential
// (internal/localauth), which only a process that can read the owner's
// 0600 file has.
//
// The rule is one table, applied to REST and MCP calls (dispatchTool) and
// to every verb a script calls (scriptVerbs), so a script cannot reach a
// gated verb its caller could not call. TestOwnerGateCoversHostArguments
// fails when a verb gains a host-path argument this table does not name.

package mcp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/scriptlib"
)

// OwnerGateEnv turns the gate off when set to "off". It is for recovering
// a machine whose clients cannot send the credential; the daemon warns at
// every start while it is set.
const OwnerGateEnv = "SPYDER_OWNER_GATE"

// ownerVerbs need the credential whatever their arguments are. The value
// says what the verb does, for the refusal.
var ownerVerbs = map[string]string{
	"verify":       "runs programs on this Mac",
	"install_app":  "puts an app on a device",
	"deploy_app":   "puts an app on a device",
	"order_add":    "makes spyder install builds on a device by itself",
	"order_remove": "removes a standing order",
	"pending_add":  "makes spyder install or launch an app by itself",
}

// ownerArgs are the arguments that need the credential when present: each
// names a host file the daemon reads or writes, or an artifact it
// installs. The value says what the argument does.
var ownerArgs = map[string]map[string]string{
	"screenshot":        {"path": "writes a file on this Mac"},
	"app_screenshot":    {"path": "writes a file on this Mac"},
	"pull_parity_frame": {"out": "writes a file on this Mac"},
	"baseline_update":   {"screenshot_path": "reads a file on this Mac"},
	"diff":              {"screenshot_path": "reads a file on this Mac"},
	"ensure_session":    {"path": "puts an app on a device"},
	"launch_player":     {"path": "puts an app on a device"},
}

// ownerArgsAnyVerb need the credential on every verb.
var ownerArgsAnyVerb = map[string]string{
	"t3_thread": "writes into an agent's thread",
}

// scriptRefArgs name a script by library name or by file; only the file
// form reads a host file the caller chose.
var scriptRefArgs = map[string][]string{
	"app_exec":   {"script_path"},
	"run_script": {"path", "name"},
}

// hostArgsExempt are host-path-looking arguments that were reviewed and
// need no credential, with the reason.
var hostArgsExempt = map[string]string{
	"reserve.script_path": "run provenance: only the script's name and source kind are recorded, nothing is returned or run",
	"verify_dismiss.cwd":  "only its basename is compared with the run's owner",
}

// ownerOnly says why calling name with args needs the owner's credential,
// or "" when it does not.
func ownerOnly(name string, args map[string]any) string {
	if why, ok := ownerVerbs[name]; ok {
		return name + " " + why
	}
	present := func(arg string) bool {
		v, ok := args[arg]
		if !ok || v == nil {
			return false
		}
		if s, isString := v.(string); isString {
			return strings.TrimSpace(s) != ""
		}
		return true
	}
	// Sorted so the same call is always refused for the same reason.
	for _, arg := range sortedKeys(ownerArgs[name]) {
		if present(arg) {
			return fmt.Sprintf("%s with %s %s", name, arg, ownerArgs[name][arg])
		}
	}
	for _, arg := range scriptRefArgs[name] {
		if ref, _ := args[arg].(string); scriptlib.IsFileRef(ref) {
			return fmt.Sprintf("%s with a file in %s reads a file on this Mac (a library name or bundled:name needs no credential)", name, arg)
		}
	}
	for _, arg := range sortedKeys(ownerArgsAnyVerb) {
		if present(arg) {
			return fmt.Sprintf("%s with %s %s", name, arg, ownerArgsAnyVerb[arg])
		}
	}
	return ""
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ownerGateOff reports whether the owner has switched the gate off.
func ownerGateOff() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(OwnerGateEnv)), "off")
}

// WarnIfOwnerGateOff logs, at daemon start, that the gate is off.
func WarnIfOwnerGateOff() {
	if ownerGateOff() {
		slog.Warn("the owner gate is OFF: any process, emulator or attached device that can reach this port can run programs on this Mac and install apps; unset "+OwnerGateEnv+" to restore it",
			"env", OwnerGateEnv)
	}
}

// ownerGate refuses a gated call from a caller that did not show the
// local credential. nil means the call may go on.
func ownerGate(ctx context.Context, name string, args map[string]any) *mcpgo.CallToolResult {
	why := ownerOnly(name, args)
	if why == "" || localauth.Trusted(ctx) || ownerGateOff() {
		return nil
	}
	slog.Warn("owner gate: refused a call without the local credential", "tool", name, "reason", why)
	res, _ := toolErr("owner_credential_required: %s, so it is only for this Mac's owner. "+
		"The spyder CLI sends the credential by itself (`spyder %s ...`, `spyder exec`). "+
		"An MCP or REST client must send the header %s with the contents of %s: "+
		"`spyder local-auth` prints how to set that up for each client.",
		why, strings.ReplaceAll(name, "_", "-"), localauth.Header, localauth.Path())
	return res
}
