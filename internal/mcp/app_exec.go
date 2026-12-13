// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// app_exec is spyder's scripting entry point (🎯T88). It runs an
// agent-supplied Starlark script server-side, exposing every spyder verb
// as a builtin so an agent can express ordered, timed, looping device
// action in one tool call — eliminating the per-action LLM round-trip
// that lets transient UI states vanish before capture.
//
// The engine (runExec) is deliberately decoupled from *Handler: it takes
// a verb map and limits, so it can be unit-tested against stub verbs with
// no devices. handleAppExec wires it to the live verb table.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/scriptlib"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// toolFunc is the shared signature of every spyder verb handler. The same
// map drives both MCP dispatch (dispatch) and the Starlark builtin bridge
// (runExec), so the two surfaces can never drift.
type toolFunc func(args map[string]any) (*mcpgo.CallToolResult, error)

const (
	// defaultExecSteps bounds Starlark interpreter steps so a runaway
	// loop cannot wedge the agent's single in-flight tool slot. Generous:
	// real action scripts use a tiny fraction of this.
	defaultExecSteps uint64 = 50_000_000
	// defaultExecDuration is the wall-clock budget when the caller omits
	// max_duration_ms. maxExecDuration is the hard ceiling.
	defaultExecDuration = 30 * time.Second
	// Multi-step device recipes (cold boot, kill/relaunch, restore polls)
	// routinely exceed 2m when Unity monopolises the main thread; the host
	// budget is the only wall-clock gate now that hops wait for the pump.
	maxExecDuration = 10 * time.Minute
	// maxSleepMillis caps a single sleep() so a script can't park on one
	// call past the duration budget; sleep also stops at the deadline.
	maxSleepMillis = int64(maxExecDuration / time.Millisecond)
	// defaultExecProgressTick is how often sleep() (and tests that
	// override execProgressTick) report progress to the dispatch
	// watchdog. Must stay well below DeadlineDeviceOp so a sleeping
	// script is not mistaken for a wedged handler (🎯T103.1).
	defaultExecProgressTick = 5 * time.Second
)

// execProgressTick is the production sleep/progress cadence. Tests
// shorten it so a sub-second watchdog can still observe beats.
var execProgressTick = defaultExecProgressTick

// execLimits are the liveness caps applied to one app_exec run. They exist
// to protect the agent's tool slot, not the (disposable test) devices.
type execLimits struct {
	MaxSteps     uint64
	MaxDuration  time.Duration
	Progress     func()        // dispatch-watchdog Beat; nil in most tests
	ProgressTick time.Duration // sleep beat period; 0 uses execProgressTick
}

// handleAppExec is the MCP entry point. It does NOT hold h.mu: builtins
// call verb handlers that take h.mu themselves, so holding it here would
// deadlock. The script runs single-threaded, so the verb calls serialise
// naturally in script order.
//
// 🎯T108: accepts either inline `script` or durable `script_path` (library
// name, bundled:name, or filesystem path). Optional `params` map is injected
// as the Starlark global `params`.
func (h *Handler) handleAppExec(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleAppExecContext(context.Background(), args)
}

func (h *Handler) handleAppExecContext(parent context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	script, params, err := resolveExecSource(args)
	if err != nil {
		return toolErr("%v", err)
	}

	dur := defaultExecDuration
	if ms, ok := args["max_duration_ms"].(float64); ok && ms > 0 {
		dur = min(time.Duration(ms)*time.Millisecond, maxExecDuration)
	}

	ctx, cancel := context.WithTimeout(parent, dur)
	defer cancel()
	return h.runScript(ctx, script, params, dur, h.scriptVerbs(ctx))
}

// verbGuard is asked immediately before a verb acts, inside the device's
// lifecycle gate when the verb has one, so nothing can change between
// its answer and the action for want of the gate. A non-nil result is
// returned to the script instead of running the verb.
type verbGuard func(ctx context.Context, name string, args map[string]any) *mcpgo.CallToolResult

// scriptVerbs is the verb table as Starlark builtins: every verb runs
// the same pre-verb checks and lifecycle gate as dispatch, and verbs
// that can wait end with ctx.
func (h *Handler) scriptVerbs(ctx context.Context) map[string]toolFunc {
	return h.guardedScriptVerbs(ctx, nil)
}

// guardedScriptVerbs is scriptVerbs with guard asked before every verb,
// after the lifecycle gate is held.
func (h *Handler) guardedScriptVerbs(ctx context.Context, guard verbGuard) map[string]toolFunc {
	verbs := h.toolHandlers()
	// app_exec is not itself a builtin — no nested scripting.
	delete(verbs, "app_exec")
	// run_script/list_scripts re-enter via handleRunScript; keep them.

	// Verbs that can wait run under the script's context, which itself ends
	// no later than the caller's dispatch deadline.
	for name, fn := range h.contextHandlers() {
		if _, ok := verbs[name]; ok {
			verbs[name] = func(callArgs map[string]any) (*mcpgo.CallToolResult, error) {
				return fn(ctx, callArgs)
			}
		}
	}
	// Builtins call handlers directly; run the same pre-verb checks as
	// dispatch (power hold, device activity — 🎯T194), after the guard.
	for name, fn := range verbs {
		verbs[name] = func(callArgs map[string]any) (*mcpgo.CallToolResult, error) {
			if guard != nil {
				if res := guard(ctx, name, callArgs); res != nil {
					return res, nil
				}
			}
			if res := h.beforeVerb(name, callArgs); res != nil {
				return res, nil
			}
			return fn(callArgs)
		}
	}
	// Builtins call handlers directly; share Dispatch's per-device lifecycle
	// gate with this interpreter's cancellation context.
	for name, fn := range verbs {
		if lifecycleTool(name) {
			verbs[name] = func(callArgs map[string]any) (*mcpgo.CallToolResult, error) {
				return h.withLifecycle(ctx, name, callArgs, fn)
			}
		}
	}
	return verbs
}

// runScript runs script with verbs as builtins under ctx and the
// interpreter's step and duration caps.
func (h *Handler) runScript(ctx context.Context, script string, params map[string]string, dur time.Duration, verbs map[string]toolFunc) (*mcpgo.CallToolResult, error) {
	// h.Health() is always non-nil (NewHandler seeds a default supervisor),
	// so the health() builtin can read the live unified report in-process.
	return runExec(ctx, script, verbs, h.Health().Model(), h.HealthReport, execLimits{
		MaxSteps:     defaultExecSteps,
		MaxDuration:  dur,
		Progress:     h.beatDispatch,
		ProgressTick: execProgressTick,
	}, params)
}

// resolveExecSource loads inline script or durable script_path + params.
func resolveExecSource(args map[string]any) (script string, params map[string]string, err error) {
	params = map[string]string{}
	if raw, ok := args["params"]; ok && raw != nil {
		switch t := raw.(type) {
		case map[string]string:
			for k, v := range t {
				params[k] = v
			}
		case map[string]any:
			for k, v := range t {
				params[k] = fmt.Sprint(v)
			}
		default:
			return "", nil, fmt.Errorf("app_exec: params must be a string map")
		}
	}

	if path, ok := args["script_path"].(string); ok && strings.TrimSpace(path) != "" {
		src, _, lerr := scriptlib.Load(path)
		if lerr != nil {
			return "", nil, lerr
		}
		return src, params, nil
	}
	script, err = requireString(args, "script")
	if err != nil {
		return "", nil, fmt.Errorf("app_exec: provide script or script_path: %w", err)
	}
	return script, params, nil
}

// runExec compiles and runs a Starlark script with verbs exposed as
// builtins, returning the ordered emitted artifacts as MCP content. A
// runtime error (including a cap breach) is reported as IsError with
// whatever was emitted before the failure preserved — never a hang.
// reportFn supplies the full health report for health() (entities + doctor + in-flight).
// params is always exposed as the Starlark global `params` (empty dict if nil).
func runExec(ctx context.Context, script string, verbs map[string]toolFunc, hm *health.Model, reportFn func() HealthReport, lim execLimits, params map[string]string) (*mcpgo.CallToolResult, error) {
	st := &execState{
		ctx:          ctx,
		health:       hm,
		reportFn:     reportFn,
		progress:     lim.Progress,
		progressTick: lim.ProgressTick,
	}

	predeclared := st.builtins(verbs, params)
	prog, err := compileExec(script, predeclared)
	if err != nil {
		// Compile/parse errors carry their own position.
		return mcpgo.NewToolResultError(fmt.Sprintf("app_exec: %v", err)), nil
	}

	thread := &starlark.Thread{Name: "app_exec"}
	thread.SetMaxExecutionSteps(lim.MaxSteps)
	stopCancel := context.AfterFunc(ctx, func() { thread.Cancel("context cancelled") })
	defer stopCancel()

	// Wall-clock guard: cancel the interpreter if it overruns. Stopped as
	// soon as Init returns so the timer never fires on the fast path.
	timer := time.AfterFunc(lim.MaxDuration, func() {
		thread.Cancel("max_duration exceeded")
	})

	_, runErr := prog.Init(thread, predeclared)
	timer.Stop()

	content := st.content()
	if runErr != nil {
		msg := runErr.Error()
		if evalErr, ok := runErr.(*starlark.EvalError); ok {
			msg = evalErr.Backtrace()
		}
		content = append(content, mcpgo.NewTextContent("app_exec error: "+msg))
		return &mcpgo.CallToolResult{Content: content, IsError: true}, nil
	}
	if len(content) == 0 {
		content = append(content, mcpgo.NewTextContent("(app_exec produced no output)"))
	}
	return &mcpgo.CallToolResult{Content: content}, nil
}

// execState accumulates the ordered output buffer across one run.
type execState struct {
	ctx          context.Context
	out          []starlark.Value
	health       *health.Model       // live health model (entities)
	reportFn     func() HealthReport // full report for health() (T99.5/T99.6)
	progress     func()
	progressTick time.Duration
}

func (st *execState) beat() {
	if st == nil || st.progress == nil {
		return
	}
	st.progress()
}

func (st *execState) progressPeriod() time.Duration {
	if st != nil && st.progressTick > 0 {
		return st.progressTick
	}
	if execProgressTick > 0 {
		return execProgressTick
	}
	return defaultExecProgressTick
}

// builtins constructs the predeclared environment: one bridge builtin per
// verb, plus emit/sleep/help/health and 🎯T108 assert/L1 helpers + params.
func (st *execState) builtins(verbs map[string]toolFunc, params map[string]string) starlark.StringDict {
	g := make(starlark.StringDict, len(verbs)+12)
	for name, fn := range verbs {
		g[name] = st.verbBuiltin(name, fn)
	}
	g["emit"] = starlark.NewBuiltin("emit", st.emit)
	g["sleep"] = starlark.NewBuiltin("sleep", st.sleep)
	g["fail"] = starlark.NewBuiltin("fail", builtinFail)
	g["help"] = starlark.NewBuiltin("help", helpBuiltin(verbs))
	g["health"] = starlark.NewBuiltin("health", st.healthBuiltin)
	g["assert_trajectory"] = starlark.NewBuiltin("assert_trajectory", builtinAssertTrajectory)
	g["assert_drag_follow"] = starlark.NewBuiltin("assert_drag_follow", builtinAssertDragFollow)
	g["assert_settle"] = starlark.NewBuiltin("assert_settle", builtinAssertSettle)
	g["resolve_target"] = starlark.NewBuiltin("resolve_target", builtinResolveTarget)
	g["find_by_label"] = starlark.NewBuiltin("find_by_label", builtinFindByLabel)
	g["find_hit_target"] = starlark.NewBuiltin("find_hit_target", builtinFindHitTarget)

	pd := starlark.NewDict(len(params))
	for k, v := range params {
		_ = pd.SetKey(starlark.String(k), starlark.String(v))
	}
	g["params"] = pd
	return g
}

// healthBuiltin returns the live HealthReport as a Starlark dict —
// the SAME body /api/v1/health serialises (entities + doctor_finding + in_flight).
func (st *execState) healthBuiltin(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(args) > 0 || len(kwargs) > 0 {
		return nil, fmt.Errorf("health: takes no arguments")
	}
	if st.reportFn != nil {
		return healthReportToStarlark(st.reportFn()), nil
	}
	return snapshotToStarlark(st.health.Snapshot()), nil
}

// verbBuiltin bridges one spyder verb to a Starlark builtin: keyword args
// become the verb's argument map, the verb runs, and its CallToolResult is
// mapped back to a Starlark value (images returned as opaque image values;
// JSON text decoded to dict/list; plain text as a string). A verb that
// reports IsError surfaces as a Starlark error carrying the script call
// position.
func (st *execState) verbBuiltin(name string, fn toolFunc) *starlark.Builtin {
	return starlark.NewBuiltin(name, func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(args) > 0 {
			return nil, fmt.Errorf("%s: pass arguments by keyword, e.g. %s(device=\"iPad\")", name, name)
		}
		argMap := make(map[string]any, len(kwargs))
		for _, kv := range kwargs {
			key, ok := starlark.AsString(kv[0])
			if !ok {
				return nil, fmt.Errorf("%s: non-string argument name %v", name, kv[0])
			}
			gv, err := starlarkToGo(kv[1])
			if err != nil {
				return nil, fmt.Errorf("%s: argument %q: %w", name, key, err)
			}
			argMap[key] = gv
		}
		st.beat()
		res, err := fn(argMap)
		st.beat()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return resultToStarlark(name, res)
	})
}

// snapshotToStarlark renders a health.Snapshot as a Starlark dict mirroring
// the JSON surface: {"at": <rfc3339>, "entities": [ {"kind","name","layer",
// "state","attempts","last_probe","evidence":[{"at","ok","detail"} …]} … ]}.
// The ID's Kind/Name/Layer are flattened onto each entity so a script reads
// e["kind"] directly rather than e["id"]["kind"].
func snapshotToStarlark(snap health.Snapshot) starlark.Value {
	entities := make([]starlark.Value, 0, len(snap.Entities))
	for _, e := range snap.Entities {
		ev := make([]starlark.Value, 0, len(e.Evidence))
		for _, o := range e.Evidence {
			d := starlark.NewDict(3)
			_ = d.SetKey(starlark.String("at"), starlark.String(o.At.Format(time.RFC3339)))
			_ = d.SetKey(starlark.String("ok"), starlark.Bool(o.OK))
			_ = d.SetKey(starlark.String("detail"), starlark.String(o.Detail))
			ev = append(ev, d)
		}
		d := starlark.NewDict(7)
		_ = d.SetKey(starlark.String("kind"), starlark.String(string(e.Kind)))
		_ = d.SetKey(starlark.String("name"), starlark.String(e.ID.Name))
		_ = d.SetKey(starlark.String("layer"), starlark.String(e.ID.Layer))
		_ = d.SetKey(starlark.String("state"), starlark.String(string(e.State)))
		_ = d.SetKey(starlark.String("attempts"), starlark.MakeInt(e.Attempts))
		_ = d.SetKey(starlark.String("last_probe"), starlark.String(e.LastProbe.Format(time.RFC3339)))
		_ = d.SetKey(starlark.String("evidence"), starlark.NewList(ev))
		entities = append(entities, d)
	}
	top := starlark.NewDict(2)
	_ = top.SetKey(starlark.String("at"), starlark.String(snap.At.Format(time.RFC3339)))
	_ = top.SetKey(starlark.String("entities"), starlark.NewList(entities))
	return top
}

// healthReportToStarlark extends snapshotToStarlark with doctor_finding + in_flight.
func healthReportToStarlark(rep HealthReport) starlark.Value {
	top := snapshotToStarlark(rep.Snapshot()).(*starlark.Dict)
	df := starlark.NewDict(3)
	_ = df.SetKey(starlark.String("wedged"), starlark.Bool(rep.DoctorFinding.Wedged))
	_ = df.SetKey(starlark.String("detail"), starlark.String(rep.DoctorFinding.Detail))
	if !rep.DoctorFinding.UpdatedAt.IsZero() {
		_ = df.SetKey(starlark.String("updated_at"), starlark.String(rep.DoctorFinding.UpdatedAt.Format(time.RFC3339)))
	}
	_ = top.SetKey(starlark.String("doctor_finding"), df)
	ops := make([]starlark.Value, 0, len(rep.InFlight))
	for _, op := range rep.InFlight {
		d := starlark.NewDict(4)
		_ = d.SetKey(starlark.String("tool"), starlark.String(op.Tool))
		_ = d.SetKey(starlark.String("device"), starlark.String(op.Device))
		_ = d.SetKey(starlark.String("started"), starlark.String(op.Started.Format(time.RFC3339)))
		_ = d.SetKey(starlark.String("elapsed_ms"), starlark.MakeInt64(op.ElapsedMs))
		ops = append(ops, d)
	}
	_ = top.SetKey(starlark.String("in_flight"), starlark.NewList(ops))
	return top
}

// emit appends a value to the output buffer in order. None is ignored, so
// a bare verb call with no meaningful return (e.g. app_input) does not add
// a null block, and the top-level-expression auto-emit (see compileExec)
// is a no-op for such calls.
func (st *execState) emit(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(kwargs) > 0 {
		return nil, fmt.Errorf("emit: takes positional values only")
	}
	for _, v := range args {
		if v == starlark.None {
			continue
		}
		st.out = append(st.out, v)
	}
	return starlark.None, nil
}

// builtinFail aborts the script with a message (hybrid smoke assertions).
func builtinFail(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var msg string
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "msg", &msg); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("fail: %s", msg)
}

// sleep pauses the script for ms milliseconds, clamped to the run's
// remaining wall-clock budget and interruptible by cancellation.
func (st *execState) sleep(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ms int64
	if err := starlark.UnpackArgs("sleep", args, kwargs, "ms", &ms); err != nil {
		return nil, err
	}
	if ms < 0 {
		return nil, fmt.Errorf("sleep: ms must be >= 0")
	}
	if ms > maxSleepMillis {
		ms = maxSleepMillis
	}
	// A requested wait is script progress — the interpreter is not
	// wedged. Tick the watchdog so a multi-minute playtest sleep does
	// not post "daemon stalled" (🎯T103.1).
	remaining := time.Duration(ms) * time.Millisecond
	tick := st.progressPeriod()
	st.beat()
	for remaining > 0 {
		chunk := min(remaining, tick)
		timer := time.NewTimer(chunk)
		select {
		case <-timer.C:
			remaining -= chunk
			if remaining > 0 {
				st.beat()
			}
		case <-st.ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, fmt.Errorf("sleep: %w", st.ctx.Err())
		}
	}
	return starlark.None, nil
}

// content renders the ordered output buffer to MCP content blocks.
func (st *execState) content() []mcpgo.Content {
	out := make([]mcpgo.Content, 0, len(st.out))
	for _, v := range st.out {
		out = append(out, valueToContent(v))
	}
	return out
}

// helpBuiltin returns a builtin that lists the available verbs, so an
// agent can discover the API from within a script (there are no per-tool
// MCP schemas once app_exec is the sole entry point). 🎯T113: an optional
// topic argument — help("app"), help("deploy"), … — returns a focused
// guide with copy-paste recipes instead of the full verb dump.
func helpBuiltin(verbs map[string]toolFunc) func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
	names := make([]string, 0, len(verbs))
	for n := range verbs {
		names = append(names, n)
	}
	sort.Strings(names)
	text := "verbs: " + strings.Join(names, ", ") +
		"\ncontrol: emit(value), sleep(ms), fail(msg), health(), params (dict)\n" +
		"t108: assert_trajectory, assert_drag_follow, assert_settle, resolve_target, find_by_label; " +
		"t109: find_hit_target(nodes=…, id|role|key=…); " +
		"list_scripts(), run_script(path=...)\n" +
		"call verbs by keyword, e.g. app_screenshot(session_id=\"...\"); " +
		"a bare expression or emit() adds to the result.\n" +
		"app_call / app_calls_batch(method=..., params={...}): RPC body key is params (args rejected). " +
		"screenshot verbs save to a file and return {path, width, height} by default; pass inline=True for the image.\n" +
		"topics: help(\"<topic>\") for a focused guide with recipes — " + helpTopicList() + "\n" +
		"reservations gate device-state-mutating verbs only (observational verbs always succeed) — help(\"reservations\")."
	return func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var topic string
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "topic?", &topic); err != nil {
			return nil, err
		}
		if topic == "" {
			return starlark.String(text), nil
		}
		guide, ok := helpTopics[topic]
		if !ok {
			return nil, fmt.Errorf("help: unknown topic %q — topics: %s", topic, helpTopicList())
		}
		return starlark.String(guide), nil
	}
}

// imageValue is an opaque Starlark value wrapping a captured image. It
// carries the base64 payload straight through to an MCP image block,
// avoiding a decode/re-encode round-trip.
type imageValue struct {
	mime string
	b64  string
}

func (imageValue) Type() string         { return "image" }
func (imageValue) Freeze()              {}
func (imageValue) Truth() starlark.Bool { return starlark.True }
func (i imageValue) String() string {
	return fmt.Sprintf("<image %s, %d b64 bytes>", i.mime, len(i.b64))
}
func (imageValue) Hash() (uint32, error) { return 0, fmt.Errorf("image is unhashable") }

// compileExec parses the script and compiles it. REPL-style, only the
// FINAL top-level expression statement is rewritten into emit(<expr>), so
// a one-liner like `app_screenshot(...)` returns its value while
// intermediate bare action calls (whose ack strings would be noise) are
// discarded like ordinary statements. Explicit emit() produces output
// anywhere. emit ignores None, so double-wrapping a trailing emit(...) is
// harmless.
func compileExec(script string, predeclared starlark.StringDict) (*starlark.Program, error) {
	// TopLevelControl allows top-level for/if (e.g. a bounded poll loop);
	// GlobalReassign lets a script reassign a top-level variable. while and
	// recursion stay disabled — bounded iteration is a safety property, and
	// the step budget backstops the rest.
	opts := &syntax.FileOptions{TopLevelControl: true, GlobalReassign: true}
	file, err := opts.Parse("script.star", script, 0)
	if err != nil {
		return nil, err
	}
	if n := len(file.Stmts); n > 0 {
		if es, ok := file.Stmts[n-1].(*syntax.ExprStmt); ok {
			start, _ := es.X.Span()
			es.X = &syntax.CallExpr{
				Fn:     &syntax.Ident{NamePos: start, Name: "emit"},
				Lparen: start,
				Args:   []syntax.Expr{es.X},
				Rparen: start,
			}
		}
	}
	isPredeclared := func(name string) bool { _, ok := predeclared[name]; return ok }
	return starlark.FileProgram(file, isPredeclared)
}

// starlarkToGo converts a Starlark argument value into the any-typed value
// the verb handlers expect in their argument map.
func starlarkToGo(v starlark.Value) (any, error) {
	switch t := v.(type) {
	case starlark.NoneType:
		return nil, nil
	case starlark.Bool:
		return bool(t), nil
	case starlark.String:
		return string(t), nil
	case starlark.Int:
		i, _ := t.Int64()
		return i, nil
	case starlark.Float:
		return float64(t), nil
	case *starlark.List:
		out := make([]any, 0, t.Len())
		it := t.Iterate()
		defer it.Done()
		var e starlark.Value
		for it.Next(&e) {
			g, err := starlarkToGo(e)
			if err != nil {
				return nil, err
			}
			out = append(out, g)
		}
		return out, nil
	case starlark.Tuple:
		out := make([]any, 0, len(t))
		for _, e := range t {
			g, err := starlarkToGo(e)
			if err != nil {
				return nil, err
			}
			out = append(out, g)
		}
		return out, nil
	case *starlark.Dict:
		out := make(map[string]any, t.Len())
		for _, item := range t.Items() {
			key, ok := starlark.AsString(item[0])
			if !ok {
				return nil, fmt.Errorf("dict key %v is not a string", item[0])
			}
			g, err := starlarkToGo(item[1])
			if err != nil {
				return nil, err
			}
			out[key] = g
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported argument type %s", v.Type())
	}
}

// goToStarlark converts a decoded JSON value (from a verb's text result)
// into a Starlark value.
func goToStarlark(v any) starlark.Value {
	switch t := v.(type) {
	case nil:
		return starlark.None
	case bool:
		return starlark.Bool(t)
	case float64:
		// JSON numbers decode as float64; present integers as ints.
		if t == float64(int64(t)) {
			return starlark.MakeInt64(int64(t))
		}
		return starlark.Float(t)
	case string:
		return starlark.String(t)
	case []any:
		elems := make([]starlark.Value, len(t))
		for i, e := range t {
			elems[i] = goToStarlark(e)
		}
		return starlark.NewList(elems)
	case map[string]any:
		d := starlark.NewDict(len(t))
		// Sorted keys for deterministic iteration.
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			_ = d.SetKey(starlark.String(k), goToStarlark(t[k]))
		}
		return d
	default:
		return starlark.String(fmt.Sprintf("%v", t))
	}
}

// resultToStarlark maps a verb's CallToolResult to the Starlark value the
// script sees. Image content becomes an opaque image value; a single JSON
// text block decodes to dict/list; other text becomes a string. An error
// result becomes a Starlark error (raised at the call site).
func resultToStarlark(name string, res *mcpgo.CallToolResult) (starlark.Value, error) {
	if res == nil {
		return starlark.None, nil
	}
	if res.IsError {
		return nil, fmt.Errorf("%s: %s", name, contentText(res.Content))
	}
	var texts []string
	for _, c := range res.Content {
		switch cc := c.(type) {
		case mcpgo.ImageContent:
			return imageValue{mime: cc.MIMEType, b64: cc.Data}, nil
		case mcpgo.TextContent:
			texts = append(texts, cc.Text)
		}
	}
	switch len(texts) {
	case 0:
		return starlark.None, nil
	case 1:
		var decoded any
		if err := json.Unmarshal([]byte(texts[0]), &decoded); err == nil {
			switch decoded.(type) {
			case map[string]any, []any:
				return goToStarlark(decoded), nil
			}
		}
		return starlark.String(texts[0]), nil
	default:
		elems := make([]starlark.Value, len(texts))
		for i, t := range texts {
			elems[i] = starlark.String(t)
		}
		return starlark.NewList(elems), nil
	}
}

// valueToContent renders one emitted Starlark value to an MCP content
// block: images as image blocks, strings as text, everything else as JSON.
func valueToContent(v starlark.Value) mcpgo.Content {
	switch t := v.(type) {
	case imageValue:
		return mcpgo.NewImageContent(t.b64, t.mime)
	case starlark.String:
		return mcpgo.NewTextContent(string(t))
	default:
		g, err := starlarkToGo(v)
		if err != nil {
			return mcpgo.NewTextContent(v.String())
		}
		data, err := json.Marshal(g)
		if err != nil {
			return mcpgo.NewTextContent(v.String())
		}
		return mcpgo.NewTextContent(string(data))
	}
}

// contentText flattens the text blocks of a result for error reporting.
func contentText(content []mcpgo.Content) string {
	var b strings.Builder
	for _, c := range content {
		if tc, ok := c.(mcpgo.TextContent); ok {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(tc.Text)
		}
	}
	if b.Len() == 0 {
		return "error"
	}
	return b.String()
}

// appExecDefinition is the MCP tool schema for app_exec. The description
// teaches the surface because, as app_exec becomes the sole entry point
// (🎯T88), there are no per-verb schemas to discover (full reference lives
// in agents-guide.md; call help() from a script for the verb list).
func appExecDefinition() mcpgo.Tool {
	return mcpgo.NewTool("app_exec",
		mcpgo.WithDescription(fmt.Sprintf("Run a Starlark script server-side with spyder's verbs as builtins — the way to drive ordered, timed, looping device action in ONE call without per-action agent round-trips (so transient UI states don't vanish between a tap and its screenshot).\n\nBuiltins: every spyder verb is a function called by keyword, e.g. `app_screenshot(session_id=\"s1\")`, `app_input(session_id=\"s1\", events=[...])`, `screenshot(device=\"iPad\")`, `app_pause(session_id=\"s1\")`, `app_step(session_id=\"s1\", frames=1)`. Plus `sleep(ms)`, `emit(value)`, `health()`, `help()` (bare = verb list; `help(\"topic\")` = focused guide with recipes — topics: app, capture, deploy, device, reservations, scripts, stream), durable scripts via `script_path` / `run_script` / `list_scripts` (🎯T108), and assert/L1 helpers (`assert_trajectory`, `assert_drag_follow`, `assert_settle`, `resolve_target`, `find_by_label`, `find_hit_target`). Global `params` dict carries script_path parameters.\n\nResult model: a bare top-level expression OR `emit(x)` appends to the ordered result. Deterministic capture: `app_pause` → `app_input` → `app_step(frames=1)` → `app_screenshot`. Caps: wall-clock timeout (default %ds, max %ds) and a step budget.", int64(defaultExecDuration/time.Second), int64(maxExecDuration/time.Second))),
		mcpgo.WithString("script",
			mcpgo.Description("Inline Starlark source. Provide this OR script_path."),
		),
		mcpgo.WithString("script_path",
			mcpgo.Description("Durable library name (e.g. skeleton), bundled:name, or filesystem path to a .star file (🎯T108)."),
		),
		mcpgo.WithObject("params",
			mcpgo.Description("Optional string map injected as the Starlark global `params` for durable scripts."),
		),
		mcpgo.WithNumber("max_duration_ms",
			mcpgo.Description(fmt.Sprintf("Wall-clock budget for the whole script in milliseconds (default %d, capped at %d).", int64(defaultExecDuration/time.Millisecond), int64(maxExecDuration/time.Millisecond))),
		),
	)
}
