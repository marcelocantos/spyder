// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"encoding/json"
	"errors"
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
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/marcelocantos/spyder/internal/localauth"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/paths"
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
	"main /auth/keys owner passkey_keys_http",
	"main /auth/keys/remove owner passkey_keys_http",
	"main /auth/ticket owner dashboard_ticket_http",
	"main /auth/redeem open",
	"main /auth/lock open",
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

// A daemon whose [::1] twin is taken does not start: the page at localhost
// would be the other process's (B2).
func TestRunFailsWhenIPv6LoopbackIsTaken(t *testing.T) {
	squatter, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	defer squatter.Close()
	port := strconv.Itoa(squatter.Addr().(*net.TCPAddr).Port)
	for _, host := range []string{"127.0.0.1", "localhost", "0.0.0.0"} {
		t.Run(host, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv(paths.DataDirEnv, t.TempDir())
			t.Setenv(DialInEnv, "off")
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var background sync.WaitGroup
			defer background.Wait()
			err := Run(ctx, Config{Addr: net.JoinHostPort(host, port), ExplicitAddr: true, Version: "test", Guest: true, Background: &background})
			if !errors.Is(err, syscall.EADDRINUSE) || !strings.Contains(err.Error(), "[::1]") {
				t.Fatalf("Run = %v, want an address-in-use failure for [::1]", err)
			}
			// It let go of the IPv4 side.
			ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
			if err != nil {
				t.Fatalf("127.0.0.1 still held after Run failed: %v", err)
			}
			ln.Close()
		})
	}
}

// Should the [::1] listener stop, the daemon hears of it, and ends; shutting
// it down is not such a stop.
func TestIPv6TwinStoppingEndsTheDaemon(t *testing.T) {
	ln4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	srv := &http.Server{Handler: http.NotFoundHandler()}
	defer srv.Close()
	errCh := serve(srv, ln4, ln6)
	_ = ln6.Close()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "[::1]") {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing said that [::1] stopped")
	}
	_ = srv.Close()
	if err := <-errCh; !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("got %v", err)
	}
}

// Passkeys are on only where nobody else can answer at localhost, and
// anywhere else the daemon says why not.
func TestPasskeyPort(t *testing.T) {
	for _, tc := range []struct {
		addr string
		twin bool
		port string
		why  string
	}{
		{"127.0.0.1:3030", true, "3030", ""},
		{"localhost:3030", true, "3030", ""},
		{"127.0.0.1:3030", false, "", "no IPv6 loopback"},
		{"0.0.0.0:3030", true, "", "every network address (0.0.0.0:3030)"},
		{":3030", false, "", "every network address (:3030)"},
		{"[::]:3030", false, "", "every network address"},
		{"[::1]:3030", false, "", "does not listen on 127.0.0.1"},
		{"192.168.1.5:3030", false, "", "does not listen on 127.0.0.1"},
		{"127.0.0.1:0", false, "", "not a fixed one"},
	} {
		port, why := passkeyPort(tc.addr, tc.twin)
		if port != tc.port || (why == "") != (tc.why == "") || !strings.Contains(why, tc.why) {
			t.Errorf("passkeyPort(%q, %v) = %q, %q", tc.addr, tc.twin, port, why)
		}
	}
}

// Through the daemon's own handler: a session does the owner's work, but
// makes no session and no key, and the routes that do ask for the owner
// even with the gate off.
func TestDashboardSessionReach(t *testing.T) {
	for _, gate := range []string{"", "off"} {
		t.Run("gate="+gate, func(t *testing.T) {
			t.Setenv(spydermcp.OwnerGateEnv, gate)
			t.Setenv(paths.DataDirEnv, t.TempDir())
			rh, cred := buildRoutes(t)
			srv := httptest.NewServer(rh)
			defer srv.Close()
			_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
			rh.passkeys.Enable(port)
			call := func(path, auth, body string) (int, string) {
				t.Helper()
				req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
				if auth != "" {
					req.Header.Set(localauth.Header, auth)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				out, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, string(out)
			}
			field := func(body, name string) string {
				var m map[string]any
				_ = json.Unmarshal([]byte(body), &m)
				v, _ := m[name].(string)
				return v
			}

			for _, path := range []string{"/auth/ticket", "/auth/register/challenge", "/auth/register", "/auth/keys", "/auth/keys/remove"} {
				if code, out := call(path, "", `{}`); code != http.StatusForbidden || !strings.Contains(out, "owner_credential_required") {
					t.Errorf("%s without the credential: %d %s", path, code, out)
				}
			}
			code, out := call("/auth/ticket", cred, `{}`)
			ticket := field(out, "ticket")
			if code != http.StatusOK || ticket == "" {
				t.Fatalf("ticket: %d", code)
			}
			_, out = call("/auth/redeem", "", `{"ticket":"`+ticket+`"}`)
			session := field(out, "session")
			if session == "" || session == cred {
				t.Fatal("no session of its own for the code")
			}
			if code, _ := call("/auth/redeem", "", `{"ticket":"`+ticket+`"}`); code != http.StatusForbidden {
				t.Errorf("the code worked twice: %d", code)
			}

			if code, _ := call("/stream/stats", session, ""); code != http.StatusOK {
				t.Errorf("an owner route refused the session: %d", code)
			}
			if code, _ := call("/auth/ticket", session, `{}`); code != http.StatusForbidden {
				t.Errorf("a session made a code: %d", code)
			}
			// No enrolment file was shown: neither the session nor the
			// credential registers a key.
			for _, auth := range []string{session, cred} {
				if code, _ := call("/auth/register/challenge", auth, ""); code != http.StatusForbidden {
					t.Errorf("a registration began with no proof from the owner's files: %d", code)
				}
			}
		})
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
