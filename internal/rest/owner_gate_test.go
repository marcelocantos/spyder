// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package rest_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/localauth"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/rest"
)

// The REST routes that are not verbs are gated like verbs: the log stream
// refuses a caller without the credential with a 403 in the shape the CLI
// reads, and serves the owner. A verb refused for want of the credential
// names the header, and an unknown verb is still a 404 to the owner.
func TestOwnerGate_RESTRoutes(t *testing.T) {
	t.Setenv(spydermcp.OwnerGateEnv, "")
	const cred = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	srv := httptest.NewServer(localauth.Middleware(cred, nil, rest.NewHandler(spydermcp.NewHandler())))
	defer srv.Close()
	post := func(path string, owner bool, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		if owner {
			req.Header.Set(localauth.Header, cred)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	code, body := post(rest.StreamPath, false, `{"device":"d"}`)
	var refusal struct{ Error, Message string }
	_ = json.Unmarshal([]byte(body), &refusal)
	if code != http.StatusForbidden || refusal.Error != "owner_credential_required" || !strings.Contains(refusal.Message, localauth.Header) {
		t.Fatalf("log_stream without the credential: %d %s", code, body)
	}
	// With it the route answers for itself (no device by that name).
	if code, body := post(rest.StreamPath, true, `{}`); code != http.StatusBadRequest || strings.Contains(body, "owner_credential_required") {
		t.Fatalf("log_stream from the owner: %d %s", code, body)
	}

	// A refused verb is a 403 in the same shape: the status is what a
	// browser trusts, since an app's error text rides in a 200.
	code, body = post(rest.Prefix+"reservations", false, `{}`)
	_ = json.Unmarshal([]byte(body), &refusal)
	if code != http.StatusForbidden || refusal.Error != "owner_credential_required" {
		t.Fatalf("reservations without the credential: %d %s", code, body)
	}
	if code, body := post(rest.Prefix+"reservations", true, `{}`); code == http.StatusForbidden || strings.Contains(body, "owner_credential_required") {
		t.Fatalf("reservations from the owner: %d %s", code, body)
	}

	// The health view for a caller without the credential says it is redacted.
	for _, tc := range []struct {
		owner bool
		want  bool
	}{{false, true}, {true, false}} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+rest.HealthPath, nil)
		if tc.owner {
			req.Header.Set(localauth.Header, cred)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var rep struct {
			Redacted bool `json:"redacted"`
		}
		err = json.NewDecoder(resp.Body).Decode(&rep)
		resp.Body.Close()
		if err != nil || rep.Redacted != tc.want {
			t.Fatalf("health with owner=%v: redacted=%v (want %v) err=%v", tc.owner, rep.Redacted, tc.want, err)
		}
	}
	if _, body := post(rest.Prefix+"devices", false, `{}`); strings.Contains(body, "owner_credential_required") {
		t.Fatalf("devices (open) without the credential: %s", body)
	}
	if code, body := post(rest.Prefix+"no_such_verb", true, `{}`); code != http.StatusNotFound {
		t.Fatalf("unknown verb from the owner: %d %s", code, body)
	}
}
