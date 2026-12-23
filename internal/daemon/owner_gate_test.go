// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/localauth"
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
