// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/localauth"
)

// 🎯T286: Build's handler is the one the daemon serves, so these requests
// exercise the guard and the local-auth credential as wired.

func guardedPost(t *testing.T, base, path, host string, hdr map[string]string, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if host != "" {
		req.Host = host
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
	return resp.StatusCode, string(raw)
}

// A rebinding page (its own name in Host) or a foreign page (its own
// Origin) reaches neither REST nor MCP; the same request as the CLI or the
// dashboard sends it does.
func TestBuildRefusesRebindingAndCrossOrigin(t *testing.T) {
	base, teardown := mcpTestServer(t)
	defer teardown()
	// pairings is an owner verb: the clients the guard lets through show the
	// credential, as the CLI and the dashboard do, since a refusal for want of
	// it is a 403 like the guard's own.
	cred, err := localauth.Read(localauth.Path())
	if err != nil {
		t.Fatalf("Build did not leave a credential: %v", err)
	}
	owner := map[string]string{localauth.Header: cred}
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
	for _, path := range []string{"/api/v1/pairings", "/mcp"} {
		body := "{}"
		if path == "/mcp" {
			body = initialize
		}
		if code, msg := guardedPost(t, base, path, "attacker.example:3030", nil, body); code != http.StatusForbidden {
			t.Errorf("%s with a rebinding Host: %d %s", path, code, msg)
		}
		if code, msg := guardedPost(t, base, path, "", map[string]string{"Origin": "https://attacker.example"}, body); code != http.StatusForbidden {
			t.Errorf("%s from a foreign Origin: %d %s", path, code, msg)
		}
		if code, msg := guardedPost(t, base, path, "", owner, body); code != http.StatusOK {
			t.Errorf("%s from a local client: %d %s", path, code, msg)
		}
		host := strings.TrimPrefix(base, "http://")
		if code, msg := guardedPost(t, base, path, "", map[string]string{"Origin": base, localauth.Header: cred}, body); code != http.StatusOK {
			t.Errorf("%s from the daemon's own origin (%s): %d %s", path, host, code, msg)
		}
	}
}

// pair_player (and so auto_confirm) over REST is refused without the
// credential in ~/.spyder/local-auth and passes the gate with it. (Pigeon is disabled in
// this build, so a trusted call ends at "pigeon is disabled".)
func TestBuildGatesAutoConfirmOnTheLocalCredential(t *testing.T) {
	base, teardown := mcpTestServer(t)
	defer teardown()
	cred, err := localauth.Read(localauth.Path())
	if err != nil {
		t.Fatalf("Build did not leave a credential: %v", err)
	}
	const args = `{"auto_confirm":true}`
	// pair_player is an owner verb, so without the credential it is refused
	// before auto_confirm is looked at.
	_, untrusted := guardedPost(t, base, "/api/v1/pair_player", "", nil, args)
	if !strings.Contains(untrusted, "owner_credential_required") {
		t.Fatalf("auto_confirm without the credential: %s", untrusted)
	}
	_, wrong := guardedPost(t, base, "/api/v1/pair_player", "", map[string]string{localauth.Header: strings.Repeat("0", len(cred))}, args)
	if !strings.Contains(wrong, "owner_credential_required") {
		t.Fatalf("auto_confirm with a wrong credential: %s", wrong)
	}
	_, trusted := guardedPost(t, base, "/api/v1/pair_player", "", map[string]string{localauth.Header: cred}, args)
	if strings.Contains(trusted, "auto_confirm refused") || !strings.Contains(trusted, "pigeon is disabled") {
		t.Fatalf("auto_confirm with the credential: %s", trusted)
	}
}
