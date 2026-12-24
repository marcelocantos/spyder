// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/testhome"
	"github.com/marcelocantos/spyder/internal/wedge"
)

// mcpCall is one MCP request to base/mcp with optional extra headers.
func mcpCall(t *testing.T, base, session string, hdr map[string]string, body any) (map[string]any, string) {
	t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	return out, resp.Header.Get("Mcp-Session-Id")
}

// The finding as reported: a caller that merely reaches the port sends a
// workflow with a shell step. Over REST and over MCP it is refused and
// nothing runs; the same request with the owner's credential runs. This
// goes through the handler the daemon serves.
func TestBuildKeepsHostCommandsForTheOwner(t *testing.T) {
	base, teardown := mcpTestServer(t)
	defer teardown()
	cred, err := localauth.Read(localauth.Path())
	if err != nil {
		t.Fatalf("Build did not leave a credential: %v", err)
	}
	owner := map[string]string{localauth.Header: cred}
	dir := t.TempDir()
	workflow := func(marker string) string {
		return "name: gate\nsteps:\n  - id: a\n    type: shell\n    command: \"touch " + filepath.Join(dir, marker) + "\"\n"
	}
	ran := func(marker string) bool {
		_, err := os.Stat(filepath.Join(dir, marker))
		return err == nil
	}
	restBody := func(marker string) string {
		b, _ := json.Marshal(map[string]any{"workflow": workflow(marker), "cwd": dir})
		return string(b)
	}

	// REST.
	_, out := guardedPost(t, base, "/api/v1/verify", "", nil, restBody("rest-anon"))
	if !strings.Contains(out, "owner_credential_required") || ran("rest-anon") {
		t.Fatalf("REST verify without the credential: ran=%v %s", ran("rest-anon"), out)
	}
	// An emulator guest reaches the host as 10.0.2.2.
	_, out = guardedPost(t, base, "/api/v1/verify", "10.0.2.2:3030", nil, restBody("rest-guest"))
	if !strings.Contains(out, "owner_credential_required") || ran("rest-guest") {
		t.Fatalf("REST verify from an emulator guest: ran=%v %s", ran("rest-guest"), out)
	}
	_, out = guardedPost(t, base, "/api/v1/verify", "", map[string]string{localauth.Header: strings.Repeat("0", len(cred))}, restBody("rest-wrong"))
	if !strings.Contains(out, "owner_credential_required") || ran("rest-wrong") {
		t.Fatalf("REST verify with a wrong credential: ran=%v %s", ran("rest-wrong"), out)
	}
	_, out = guardedPost(t, base, "/api/v1/verify", "", owner, restBody("rest-owner"))
	if strings.Contains(out, "owner_credential_required") || !ran("rest-owner") {
		t.Fatalf("REST verify with the credential: ran=%v %s", ran("rest-owner"), out)
	}

	// MCP: the one advertised tool is app_exec; verify is a builtin in it.
	call := func(hdr map[string]string, marker string) string {
		_, sid := mcpCall(t, base, "", hdr, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{},
				"clientInfo": map[string]any{"name": "t", "version": "1"}},
		})
		wf, _ := json.Marshal(workflow(marker))
		// Its own working directory: a pass record in dir would let the run
		// reuse the REST run's step instead of running this one.
		cwd, _ := json.Marshal(t.TempDir())
		resp, _ := mcpCall(t, base, sid, hdr, map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": "app_exec",
				"arguments": map[string]any{"script": "emit(verify(workflow=" + string(wf) + ", cwd=" + string(cwd) + "))"}},
		})
		b, _ := json.Marshal(resp)
		return string(b)
	}
	if out := call(nil, "mcp-anon"); !strings.Contains(out, "owner_credential_required") || ran("mcp-anon") {
		t.Fatalf("MCP verify without the credential: ran=%v %s", ran("mcp-anon"), out)
	}
	if out := call(owner, "mcp-owner"); strings.Contains(out, "owner_credential_required") || !ran("mcp-owner") {
		t.Fatalf("MCP verify with the credential: ran=%v %s", ran("mcp-owner"), out)
	}
}

// The listener a device is given serves the player's relay route and
// nothing else: no REST verb, no MCP, no dashboard.
func TestBuildDeviceRelayServesOnlyThePlayerRoute(t *testing.T) {
	testhome.Set(t, t.TempDir())
	var background sync.WaitGroup
	_, _, handler, logCapMgr, appChanMgr := Build(Config{Version: "test", Background: &background})
	t.Cleanup(func() {
		if appChanMgr != nil {
			appChanMgr.Close()
		}
		if logCapMgr != nil {
			logCapMgr.Close()
		}
		background.Wait()
	})
	relay := handler.DeviceRelayHandler()
	if relay == nil {
		t.Fatal("Build left no device relay handler")
	}
	ts := httptest.NewServer(relay)
	defer ts.Close()

	cred, _ := localauth.Read(localauth.Path())
	owner := map[string]string{localauth.Header: cred}
	for _, path := range []string{"/api/v1/verify", "/api/v1/devices", "/api/v1/install_app", "/mcp", "/dashboard", "/stream/servers", "/ws/server", "/"} {
		// Even the owner's credential opens nothing here.
		if code, body := guardedPost(t, ts.URL, path, "", owner, `{}`); code != http.StatusNotFound {
			t.Errorf("device relay served %s: %d %s", path, code, body)
		}
	}
	// The player's route is there (a plain POST is not a WebSocket
	// upgrade, so it is refused by the relay, not by the mux).
	if code, body := guardedPost(t, ts.URL, "/ws/wire?name=x", "", nil, ``); strings.Contains(body, "404 page not found") {
		t.Errorf("device relay does not serve /ws/wire: %d %s", code, body)
	}
	// The DNS-rebinding guard covers this listener too.
	if code, _ := guardedPost(t, ts.URL, "/ws/wire?name=x", "evil.example", nil, ``); code != http.StatusForbidden {
		t.Errorf("device relay accepted a foreign Host: %d", code)
	}
}

func TestDeviceRelayAddr(t *testing.T) {
	for main, want := range map[string]string{
		"127.0.0.1:3030": "127.0.0.1:3034",
		":3030":          "127.0.0.1:3034",
		"0.0.0.0:3131":   "127.0.0.1:3135",
		"127.0.0.1:0":    "127.0.0.1:0",
	} {
		if got := deviceRelayAddr(main); got != want {
			t.Errorf("deviceRelayAddr(%q) = %q, want %q", main, got, want)
		}
	}
	t.Setenv("SPYDER_DEVICE_RELAY_ADDR", "127.0.0.1:4000")
	if got := deviceRelayAddr("127.0.0.1:3030"); got != "127.0.0.1:4000" {
		t.Errorf("override ignored: %q", got)
	}
}

// The round-2 probe, as run: with no credential and Host 10.0.2.2:3030
// (an emulator guest), plant a library through baseline_update's
// screenshot_base64, then start an app with DYLD_INSERT_LIBRARIES naming
// it. Every step of the chain, and each other way in the review found, is
// refused and leaves nothing on disk. The owner's own calls still reach
// the verbs.
func TestBuildRefusesTheHostCodeProbe(t *testing.T) {
	base, teardown := mcpTestServer(t)
	defer teardown()
	home := os.Getenv("HOME")
	const guest = "10.0.2.2:3030"
	// A Mach-O header: what the probe planted.
	dylib := append([]byte{0xcf, 0xfa, 0xed, 0xfe, 0x0c, 0x00, 0x00, 0x01}, []byte("probe-payload")...)
	b64 := base64.StdEncoding.EncodeToString(dylib)
	planted := func() string {
		var found string
		_ = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if data, rerr := os.ReadFile(p); rerr == nil && bytes.Contains(data, []byte("probe-payload")) {
				found = p
			}
			return nil
		})
		return found
	}
	body := func(args map[string]any) string {
		b, _ := json.Marshal(args)
		return string(b)
	}

	for _, tc := range []struct {
		verb string
		args map[string]any
	}{
		{"baseline_update", map[string]any{"suite": "s", "case": "libprobe", "screenshot_base64": b64}},
		{"launch_app", map[string]any{"device": "sim", "bundle_id": "com.x", "env": map[string]any{"DYLD_INSERT_LIBRARIES": "/tmp/libprobe.png"}}},
		{"app_spawn", map[string]any{"device": "sim", "bundle_id": "com.x", "env": map[string]any{"DYLD_INSERT_LIBRARIES": "/tmp/libprobe.png"}}},
		{"ensure_session", map[string]any{"device": "sim", "bundle_id": "com.x", "env": map[string]any{"LD_PRELOAD": "/tmp/libprobe.png"}}},
		{"pull_parity_frame", map[string]any{"device": "sim", "seq": 1, "bundle_id": "com.apple.mobilesafari"}},
		{"reserve", map[string]any{"device": "d", "script_path": "/tmp/planted/x.star"}},
		{"notify_when_connected", map[string]any{"device": "d", "webhook_url": "http://example.invalid/"}},
		{"notification_subscribe", map[string]any{"events": []any{"device.connected"}, "webhook_url": "http://example.invalid/"}},
		{"verify_answer", map[string]any{"run_id": "r", "gate_id": "g", "choice_id": "pass"}},
		{"verify_now", map[string]any{"run_id": "r", "step_id": "s"}},
		{"verify_detail", map[string]any{"run_id": "r"}},
		{"uninstall_app", map[string]any{"device": "d", "bundle_id": "com.x"}},
		{"input_tap", map[string]any{"device": "d", "x": 1, "y": 1}},
		{"telemetry_query", map[string]any{"sql": "select 1"}},
		{"no_such_verb", map[string]any{}},
	} {
		_, out := guardedPost(t, base, "/api/v1/"+tc.verb, guest, nil, body(tc.args))
		if !strings.Contains(out, "owner_credential_required") {
			t.Errorf("%s from an emulator guest without the credential was not refused: %s", tc.verb, out)
		}
		if strings.Contains(out, home) {
			t.Errorf("%s: the refusal shows a path under the owner's home: %s", tc.verb, out)
		}
	}
	if p := planted(); p != "" {
		t.Fatalf("a caller without the credential planted bytes at %s", p)
	}

	// The dashboard's reads stay open, and its app screenshot only inline.
	for _, verb := range []string{"devices", "app_channel_list", "battery_history"} {
		if _, out := guardedPost(t, base, "/api/v1/"+verb, guest, nil, `{}`); strings.Contains(out, "owner_credential_required") {
			t.Errorf("%s (a dashboard read) was refused: %s", verb, out)
		}
	}
	if _, out := guardedPost(t, base, "/api/v1/app_screenshot", guest, nil, body(map[string]any{"path": filepath.Join(home, "x.png")})); !strings.Contains(out, "owner_credential_required") {
		t.Errorf("app_screenshot with a path was not refused: %s", out)
	}

	// The log stream and the verify report are routes, not verbs, and are
	// gated the same way.
	if _, out := guardedPost(t, base, "/api/v1/log_stream", guest, nil, `{"device":"d"}`); !strings.Contains(out, "owner_credential_required") {
		t.Errorf("log_stream without the credential: %s", out)
	}
	req, _ := http.NewRequest(http.MethodGet, base+"/verify/runs/r1/report.json", nil)
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(raw), "owner_credential_required") {
			t.Errorf("verify report without the credential: %d %s", resp.StatusCode, raw)
		}
	}

	// The owner: the gate lets the call through, and baseline_update still
	// refuses bytes that are not a PNG.
	cred, err := localauth.Read(localauth.Path())
	if err != nil {
		t.Fatal(err)
	}
	owner := map[string]string{localauth.Header: cred}
	_, out := guardedPost(t, base, "/api/v1/baseline_update", "", owner, body(map[string]any{"suite": "s", "case": "libprobe", "screenshot_base64": b64}))
	if strings.Contains(out, "owner_credential_required") || !strings.Contains(out, "PNG") {
		t.Errorf("owner baseline_update of a non-PNG: want a PNG refusal, got %s", out)
	}
	if p := planted(); p != "" {
		t.Fatalf("baseline_update stored bytes that are not a PNG at %s", p)
	}
	_, out = guardedPost(t, base, "/api/v1/devices", "", owner, `{}`)
	if strings.Contains(out, "owner_credential_required") {
		t.Errorf("owner devices refused: %s", out)
	}
}

// A daemon on 127.0.0.1 also holds [::1] on its port, so a client that
// dials localhost (::1 first) cannot be answered by another process.
func TestListenIPv6TwinHoldsTheLoopbackPort(t *testing.T) {
	ln4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln4.Close()
	port := ln4.Addr().(*net.TCPAddr).Port
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	ln6, err := listenIPv6Twin(addr)
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	if ln6 == nil {
		t.Fatal("no twin for 127.0.0.1 with a fixed port")
	}
	defer ln6.Close()
	if squatter, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
		squatter.Close()
		t.Fatal("another process could still bind [::1] on the daemon's port")
	}
	for _, other := range []string{":3030", "[::]:3030", "0.0.0.0:0", "127.0.0.1:0", "[::1]:3030"} {
		if ln, err := listenIPv6Twin(other); ln != nil || err != nil {
			if ln != nil {
				ln.Close()
			}
			t.Errorf("listenIPv6Twin(%q) = %v, %v; want nothing", other, ln, err)
		}
	}
}

// At start the daemon records what it found about the sudo grants, so
// health shows a live grant for the old helper.
func TestReportSudoGrantsRecordsForHealth(t *testing.T) {
	reportSudoGrants(context.Background(), func(context.Context) wedge.SudoGrants {
		return wedge.SudoGrants{LegacyHelper: wedge.GrantPresent, LegacyHelperPath: "/opt/homebrew/bin/spyder-killusbmuxd", Recovery: wedge.GrantAbsent}
	})
	g := wedge.LastSudoGrants()
	if g == nil || g.LegacyHelper != wedge.GrantPresent || len(g.Problems()) == 0 {
		t.Fatalf("recorded grants: %+v", g)
	}
}
