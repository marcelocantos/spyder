// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/marcelocantos/spyder/internal/localauth"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/verify"
	"github.com/marcelocantos/spyder/internal/wedge"
)

// wantRoutes is every route the daemon serves and how it meets the owner
// gate. Adding a route to Build fails this test until it is listed here,
// which is where its class is reviewed: a route that is not "owner" is a
// decision that any process that can reach the port may call it (open), or
// that its handler applies the gate itself (self-gated).
var wantRoutes = []string{
	"main /mcp self-gated",
	"main /api/v1/ self-gated",
	"main /dashboard open",
	"main /dashboard/ open",
	"main /auth/status open",
	"main /auth/unlock/challenge open",
	"main /auth/unlock open",
	"main /auth/register/challenge owner passkey_register_http",
	"main /auth/register owner passkey_register_http",
	"main /ws/verify owner verify_feed_ws",
	"main /verify/runs/ owner verify_report_http",
	"main /player open",
	"main /player/ open",
	"main /ws/server open",
	"main /ws/server/wire/ open",
	"main /stream/player/ open",
	"main /ws/wire open",
	"main /stream/servers open",
	"main /stream/sessions owner stream_sessions_http",
	"main /stream/stats owner stream_stats_http",
	"device /ws/wire open",
}

func buildRoutes(t *testing.T) (routedHandler, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	var background sync.WaitGroup
	handler, _, _, logCapMgr, appChanMgr := Build(Config{Version: "test", Background: &background})
	t.Cleanup(func() {
		if appChanMgr != nil {
			appChanMgr.Close()
		}
		if logCapMgr != nil {
			logCapMgr.Close()
		}
		background.Wait()
	})
	rh, ok := handler.(routedHandler)
	if !ok {
		t.Fatalf("Build returned %T, not a routedHandler: every route must go through a routeTable", handler)
	}
	cred, err := localauth.Read(localauth.Path())
	if err != nil {
		t.Fatalf("Build left no credential: %v", err)
	}
	return rh, cred
}

func routeLines(routes []Route) []string {
	var lines []string
	for _, r := range routes {
		line := r.Listener + " " + r.Pattern + " " + string(r.Class)
		if r.Class == RouteOwner {
			line += " " + r.Gate
		}
		lines = append(lines, line)
	}
	return lines
}

// The set of routes is the one wantRoutes names, and every route that is
// not owner-gated says why.
func TestRoutesAreClassified(t *testing.T) {
	rh, _ := buildRoutes(t)
	got := routeLines(rh.Routes())
	want := append([]string(nil), wantRoutes...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("routes differ from wantRoutes (classify a new route there)\n got: %v\nwant: %v", got, want)
	}
	for _, r := range rh.Routes() {
		if r.Class != RouteOwner && strings.TrimSpace(r.Reason) == "" {
			t.Errorf("%s %s is %s with no reason", r.Listener, r.Pattern, r.Class)
		}
	}
}

// Every owner route refuses a caller without the credential, before its
// handler runs, and lets the owner through.
func TestOwnerRoutesRefuseWithoutTheCredential(t *testing.T) {
	t.Setenv("SPYDER_OWNER_GATE", "")
	rh, cred := buildRoutes(t)
	for _, r := range rh.Routes() {
		if r.Class != RouteOwner {
			continue
		}
		path := r.Pattern
		if strings.HasSuffix(path, "/") {
			path += "x/report.json"
		}
		do := func(auth bool) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3030"+path, nil)
			if auth {
				req.Header.Set(localauth.Header, cred)
			}
			rec := httptest.NewRecorder()
			rh.ServeHTTP(rec, req)
			return rec
		}
		rec := do(false)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "owner_credential_required") {
			t.Errorf("%s without the credential: %d %s", path, rec.Code, rec.Body.String())
		}
		if rec := do(true); rec.Code == http.StatusForbidden {
			t.Errorf("%s with the credential was refused: %s", path, rec.Body.String())
		}
	}
}

// The verify feed needs the credential, which a browser sends as a
// WebSocket subprotocol; without it the upgrade is refused.
func TestVerifyFeedNeedsTheCredential(t *testing.T) {
	t.Setenv("SPYDER_OWNER_GATE", "")
	rh, cred := buildRoutes(t)
	ts := httptest.NewServer(rh)
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + verify.WSPath
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: []string{verify.WSProtocol}}); err == nil {
		c.Close(websocket.StatusNormalClosure, "")
		t.Fatal("the verify feed accepted a caller without the credential")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("without the credential: %v %v", resp, err)
	}
	if c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: []string{verify.WSProtocol, localauth.SubprotocolPrefix + strings.Repeat("0", len(cred))}}); err == nil {
		c.Close(websocket.StatusNormalClosure, "")
		t.Fatal("the verify feed accepted a wrong credential")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("with a wrong credential: %v %v", resp, err)
	}
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: []string{verify.WSProtocol, localauth.SubprotocolPrefix + cred}})
	if err != nil {
		t.Fatalf("with the credential: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	if c.Subprotocol() != verify.WSProtocol {
		t.Fatalf("negotiated %q, want %q (never the credential)", c.Subprotocol(), verify.WSProtocol)
	}
	if _, data, err := c.Read(ctx); err != nil || !strings.Contains(string(data), "runs") {
		t.Fatalf("first message: %q %v", data, err)
	}
}

// Anyone who reaches the port may ask whether the daemon is well; the sudo
// grant paths, the doctor detail and the calls in flight are the owner's.
func TestHealthDetailIsOwnersOnly(t *testing.T) {
	t.Setenv("SPYDER_OWNER_GATE", "")
	rh, cred := buildRoutes(t)
	wedge.RecordSudoGrants(wedge.SudoGrants{LegacyHelper: wedge.GrantPresent, LegacyHelperPath: "/opt/homebrew/bin/spyder-killusbmuxd", Recovery: wedge.GrantAbsent})
	wedge.RecordDoctorFinding(true, "detail-for-the-owner")
	get := func(auth bool) string {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3030/api/v1/health", nil)
		if auth {
			req.Header.Set(localauth.Header, cred)
		}
		rec := httptest.NewRecorder()
		rh.ServeHTTP(rec, req)
		body, _ := io.ReadAll(rec.Body)
		return string(body)
	}
	open := get(false)
	for _, secret := range []string{"spyder-killusbmuxd", "sudo_grants", "detail-for-the-owner"} {
		if strings.Contains(open, secret) {
			t.Errorf("health without the credential shows %q: %s", secret, open)
		}
	}
	if !strings.Contains(open, `"owner_gate"`) {
		t.Errorf("health without the credential lost owner_gate: %s", open)
	}
	owner := get(true)
	for _, want := range []string{"spyder-killusbmuxd", "detail-for-the-owner"} {
		if !strings.Contains(owner, want) {
			t.Errorf("health with the credential lacks %q: %s", want, owner)
		}
	}
}

// A [::1] twin that cannot be bound is a finding for the owner: health, and
// so status and doctor, show it.
func TestFailedIPv6TwinShowsInHealth(t *testing.T) {
	squatter, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	defer squatter.Close()
	port := strconv.Itoa(squatter.Addr().(*net.TCPAddr).Port)
	defer spydermcp.SetListenIssue("ipv6-twin", "")

	startIPv6Twin(net.JoinHostPort("127.0.0.1", port), &http.Server{})
	issues := spydermcp.NewHandler().HealthReport().ListenIssues
	if len(issues) != 1 || !strings.Contains(issues[0], "[::1]") {
		t.Fatalf("health listen_issues = %v", issues)
	}
	if red := spydermcp.NewHandler().HealthReport().Redacted().ListenIssues; len(red) != 1 {
		t.Fatalf("the redacted health view hides the listen issue: %v", red)
	}
}

// The daemon's source has one place that makes a mux (routes.go) and no
// route registered on anything else, so a route cannot skip its class. A
// new listener is a new http.Server, which must serve a routedHandler or
// a handler made from a routeTable.
func TestOnlyTheRouteTableMakesRoutes(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "routes.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := string(src)
		for _, banned := range []string{"http.NewServeMux", "http.HandleFunc(", "http.Handle(", "mux.Handle(", "mux.HandleFunc("} {
			if strings.Contains(text, banned) {
				t.Errorf("%s uses %s: register a route through a routeTable, which asks for its owner-gate class", f, banned)
			}
		}
		if n := strings.Count(text, "http.Server{"); n > 0 && f != "daemon.go" {
			t.Errorf("%s makes an http.Server: serve a routeTable's handler", f)
		} else if f == "daemon.go" && n != 2 {
			t.Errorf("daemon.go makes %d http.Servers, want the main listener and the device relay: a new listener must serve a routeTable", n)
		}
	}
}
