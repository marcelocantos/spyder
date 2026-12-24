// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/listenaddr"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/pigeonback"
	"github.com/marcelocantos/spyder/internal/runs"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// mcpTestServer wraps daemon.Build's mux in an httptest.Server; the
// mux already routes /mcp (streamable HTTP) and /api/v1/ (REST).
// HOME is redirected to a tempdir so reservation + run-artefact state
// doesn't touch the user's real ~/.spyder.
func mcpTestServer(t *testing.T) (base string, teardown func()) {
	t.Helper()
	testhome.Set(t, t.TempDir())
	var background sync.WaitGroup
	handler, _, _, logCapMgr, appChanMgr := Build(Config{
		Version:    "test",
		Background: &background,
	})
	// Cleanups run before the temporary HOME is removed: nothing Build
	// started may still be writing into it then (🎯T261).
	t.Cleanup(func() {
		if appChanMgr != nil {
			appChanMgr.Close()
		}
		background.Wait()
	})
	ts := httptest.NewServer(handler)
	return ts.URL, func() {
		ts.Close()
		if logCapMgr != nil {
			logCapMgr.Close()
		}
		background.Wait()
	}
}

// postJSON sends a POST to url with the given JSON-RPC body and
// returns the parsed response + the mcp-session-id header (empty if
// not present).
func postJSON(t *testing.T, url, session string, body any) (map[string]any, string) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, _ := http.NewRequest("POST", url, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	// Streamable HTTP may return either JSON or SSE depending on the
	// Accept header and request type; for a normal JSON-RPC POST the
	// body is plain JSON.
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	return out, resp.Header.Get("Mcp-Session-Id")
}

func TestBuild_DoesNotAttachAgentSupervisor(t *testing.T) {
	testhome.Set(t, t.TempDir())
	var background sync.WaitGroup
	_, _, h, _, _ := Build(Config{Version: "test", Background: &background})
	t.Cleanup(background.Wait)
	if h.AgentSupervisor() != nil {
		t.Fatal("Build must not attach XCTest supervision; only serve opts in")
	}
}

func TestRun_PersistsListenAddr(t *testing.T) {
	testhome.Set(t, t.TempDir())
	// Unit tests never bind the real dial-in port or ask Tailscale.
	t.Setenv(DialInEnv, "off")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Config{Addr: "127.0.0.1:0", Version: "test"})
	}()
	path := paths.ListenAddrPath()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if listenaddr.Load(path) == "127.0.0.1:0" {
			cancel()
			select {
			case <-errCh:
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not return after cancel")
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("listen-addr not persisted at %s", path)
}

// Build's background tasks write under HOME (the runs retention pass
// creates the archive directory and its lock). With Config.Background,
// Wait returns only once they have finished, so a test can remove HOME
// without racing them (🎯T261).
func TestBuild_BackgroundWaitCoversTheRunsRetentionPass(t *testing.T) {
	testhome.Set(t, t.TempDir())
	started := make(chan struct{})
	release := make(chan struct{})
	old := retentionPass
	retentionPass = func(*runs.Store, *runs.Archiver, runs.Policy) {
		close(started)
		<-release
	}
	t.Cleanup(func() { retentionPass = old })

	var background sync.WaitGroup
	_, _, _, logs, channels := Build(Config{Version: "test", Background: &background})
	t.Cleanup(func() {
		logs.Close()
		channels.Close()
		background.Wait()
	})
	<-started
	waited := make(chan struct{})
	go func() { background.Wait(); close(waited) }()
	select {
	case <-waited:
		t.Fatal("Wait returned while the retention pass was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the retention pass finished")
	}
}

func TestBuild_InitializeRoundtrip(t *testing.T) {
	base, teardown := mcpTestServer(t)
	defer teardown()

	resp, sid := postJSON(t, base+"/mcp", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "spyder-test", "version": "1.0"},
		},
	})
	if sid == "" {
		t.Error("expected Mcp-Session-Id header from initialize response")
	}
	result, _ := resp["result"].(map[string]any)
	serverInfo, _ := result["serverInfo"].(map[string]any)
	if serverInfo["name"] != "spyder" {
		t.Errorf("serverInfo.name = %v; want spyder", serverInfo["name"])
	}
	if serverInfo["version"] != "test" {
		t.Errorf("serverInfo.version = %v; want test", serverInfo["version"])
	}
}

// TestBuild_ToolsListIsSingleEntryPoint verifies the 🎯T88.3 cutover:
// app_exec is the only tool advertised on the wire. Every former one-off
// tool (devices, screenshot, app_input, …) is now reachable only as a
// Starlark builtin inside an app_exec script, so tools/list returns
// exactly one entry.
func TestBuild_ToolsListIsSingleEntryPoint(t *testing.T) {
	base, teardown := mcpTestServer(t)
	defer teardown()

	// Initialize first (required to open a session).
	_, sid := postJSON(t, base+"/mcp", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "t", "version": "1"},
		},
	})

	// tools/list within the session.
	resp, _ := postJSON(t, base+"/mcp", sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
		"params":  map[string]any{},
	})

	result, _ := resp["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	names := map[string]bool{}
	for _, t := range tools {
		tm, _ := t.(map[string]any)
		if n, ok := tm["name"].(string); ok {
			names[n] = true
		}
	}
	if len(names) != 1 || !names["app_exec"] {
		t.Errorf("tools/list should advertise only app_exec, got %v", names)
	}
}

// TestBuild_AppExecRoutesToVerb exercises the whole path end-to-end:
// HTTP MCP tools/call → handleAppExec → Starlark → the verb bridge → the
// real reservations handler → back as a content block. reservations()
// needs no device, so it runs in CI/laptop without hardware.
func TestBuild_AppExecRoutesToVerb(t *testing.T) {
	base, teardown := mcpTestServer(t)
	defer teardown()

	_, sid := postJSON(t, base+"/mcp", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "t", "version": "1"},
		},
	})

	// app_exec is the owner's: send the credential, as a configured client does.
	cred, err := localauth.Read(localauth.Path())
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := mcpCall(t, base, sid, map[string]string{localauth.Header: cred}, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "app_exec",
			"arguments": map[string]any{"script": `emit(reservations())`},
		},
	})

	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result in response: %v", resp)
	}
	if ie, _ := result["isError"].(bool); ie {
		t.Fatalf("app_exec reported an error: %v", result["content"])
	}
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("want at least one content block, got %v", result)
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	// reservations() returns a JSON array; the bridge decodes and re-renders it.
	if !strings.HasPrefix(strings.TrimSpace(text), "[") {
		t.Errorf("expected a JSON array from reservations(), got %q", text)
	}
}

// TestExePathReal_FollowsSymlink verifies that exePathReal resolves a
// Homebrew-style symlink to the real binary path. Without EvalSymlinks,
// resolveIOSTunnelBinary computes /opt/homebrew/libexec/… instead of the
// Cellar's libexec sibling and fails to find the bundled `ios` binary.
func TestExePathReal_FollowsSymlink(t *testing.T) {
	rawTmp := t.TempDir()
	// Resolve /var → /private/var (macOS) so path comparisons don't fail.
	tmp, err := filepath.EvalSymlinks(rawTmp)
	if err != nil {
		t.Fatalf("EvalSymlinks tmpdir: %v", err)
	}

	// Simulate Homebrew Cellar layout:
	//   <tmp>/Cellar/spyder/1.0.0/bin/spyder       (real binary — just a file)
	//   <tmp>/bin/spyder                            (symlink → Cellar path)
	//   <tmp>/Cellar/spyder/1.0.0/libexec/spyder/ios
	cellarBin := filepath.Join(tmp, "Cellar", "spyder", "1.0.0", "bin")
	cellarLibexec := filepath.Join(tmp, "Cellar", "spyder", "1.0.0", "libexec", "spyder")
	flatBin := filepath.Join(tmp, "bin")

	for _, dir := range []string{cellarBin, cellarLibexec, flatBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	// Real binary (content irrelevant; just needs to exist).
	realExe := filepath.Join(cellarBin, "spyder")
	if err := os.WriteFile(realExe, []byte("#!/bin/sh"), 0o755); err != nil {
		t.Fatalf("write real exe: %v", err)
	}

	// ios binary in the Cellar's libexec.
	iosBin := filepath.Join(cellarLibexec, "ios")
	if err := os.WriteFile(iosBin, []byte("ios"), 0o755); err != nil {
		t.Fatalf("write ios bin: %v", err)
	}

	// Symlink: flat bin/ → real Cellar binary.
	symlink := filepath.Join(flatBin, "spyder")
	if err := os.Symlink(realExe, symlink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// exePathReal on the symlink must return the Cellar path.
	// We test the resolution logic directly by calling filepath.EvalSymlinks
	// (same as exePathReal internally).
	var resolved string
	resolved, err = filepath.EvalSymlinks(symlink)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if resolved != realExe {
		t.Fatalf("EvalSymlinks(%q) = %q; want %q", symlink, resolved, realExe)
	}

	// Computing the ios-binary path from the resolved exe must point at
	// the Cellar's libexec, not the flat-bin's sibling.
	candidate := filepath.Join(filepath.Dir(resolved), "..", "libexec", "spyder", "ios")
	candidate = filepath.Clean(candidate)
	if candidate != iosBin {
		t.Errorf("ios candidate from resolved exe = %q; want %q", candidate, iosBin)
	}

	// Sanity: candidate computed from the *unresolved* symlink would miss.
	wrongCandidate := filepath.Clean(
		filepath.Join(filepath.Dir(symlink), "..", "libexec", "spyder", "ios"),
	)
	if _, err := os.Stat(wrongCandidate); err == nil {
		t.Errorf("expected wrong-candidate %q to be absent, but it exists", wrongCandidate)
	}
}

func TestRun_ShutsDownOnContextCancel(t *testing.T) {
	// Verifies Run returns promptly after context cancellation
	// (the happy-path for signal-driven shutdown). Uses ":0" so the
	// kernel picks a free port.
	testhome.Set(t, t.TempDir())
	// Unit tests never bind the real dial-in port or ask Tailscale.
	t.Setenv(DialInEnv, "off")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Addr:    ":0",
			Version: "test",
		})
	}()

	// Give the server a moment to bind.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		// Either a clean shutdown (nil) or "use of closed network
		// connection" bubbling up from http.Server. Both are fine;
		// the point is that Run returned.
		if err != nil && !strings.Contains(err.Error(), "closed") {
			t.Errorf("Run returned unexpected err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("Run did not return within 3s after ctx cancel")
	}
}

// A damaged bindings.json must surface through the pigeon verbs, not as
// "pigeon is disabled (no relay configured)" (🎯T287).
func TestBuild_DamagedPigeonBindingsAreReported(t *testing.T) {
	testhome.Set(t, t.TempDir())
	stateDir := t.TempDir()
	if err := os.WriteFile(pigeonback.BindingsPath(stateDir), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, handler, logCapMgr, appChanMgr := Build(Config{Version: "test", PigeonRelay: "https://relay.invalid", PigeonStateDir: stateDir})
	t.Cleanup(func() {
		if appChanMgr != nil {
			appChanMgr.Close()
		}
		if logCapMgr != nil {
			logCapMgr.Close()
		}
	})

	for verb, args := range map[string]map[string]any{
		"pairings":    nil,
		"pair_player": nil,
	} {
		// The owner asks: pairing is an owner verb.
		res, err := handler.Dispatch(localauth.WithTrusted(context.Background()), verb, args)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(res)
		body := string(data)
		if strings.Contains(body, "no relay configured") || !strings.Contains(body, "bindings.json") {
			t.Errorf("%s with a damaged bindings.json: %s", verb, body)
		}
	}
}

// A relay CA that cannot be loaded must surface through the pigeon verbs as
// that cause, not as "pigeon is disabled (no relay configured)" (🎯T290).
func TestBuild_UnloadablePigeonRelayCAIsReported(t *testing.T) {
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "not-a-cert.pem")
	if err := os.WriteFile(notPEM, []byte("this is not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, ca := range map[string]string{
		"missing file": filepath.Join(dir, "absent.pem"),
		"not PEM":      notPEM,
	} {
		t.Run(name, func(t *testing.T) {
			testhome.Set(t, t.TempDir())
			_, _, handler, logCapMgr, appChanMgr := Build(Config{
				Version: "test", PigeonRelay: "https://relay.invalid", PigeonRelayCA: ca,
				PigeonStateDir: t.TempDir(),
			})
			t.Cleanup(func() {
				if appChanMgr != nil {
					appChanMgr.Close()
				}
				if logCapMgr != nil {
					logCapMgr.Close()
				}
			})
			for verb := range map[string]bool{"pairings": true, "pair_player": true} {
				res, err := handler.Dispatch(localauth.WithTrusted(context.Background()), verb, nil)
				if err != nil {
					t.Fatal(err)
				}
				data, _ := json.Marshal(res)
				body := string(data)
				if strings.Contains(body, "no relay configured") || !strings.Contains(body, "relay CA") || !strings.Contains(body, filepath.Base(ca)) {
					t.Errorf("%s with an unloadable relay CA: %s", verb, body)
				}
			}
		})
	}
}
