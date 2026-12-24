// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/paths"
)

// The launch page carries the one-time code only in the fragment, cannot be
// broken out of by the URL, and is written 0600.
func TestDashboardLaunchPage(t *testing.T) {
	const cred = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	page, err := dashboardLaunchPage("http://127.0.0.1:3030/dashboard</script><script>alert(1)", cred)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(page), "</script>") != 1 {
		t.Fatalf("the URL ended the script: %s", page)
	}
	if !strings.Contains(string(page), `#ticket=`+cred+`"`) || strings.Contains(string(page), "?ticket=") {
		t.Fatalf("the code is not (only) in the fragment: %s", page)
	}
	path := filepath.Join(t.TempDir(), "sub", "dashboard-open.html")
	if err := localauth.WritePrivate(path, page); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("launch file mode: %v %v", fi.Mode().Perm(), err)
	}
}

// A daemon named as localhost is dialled at 127.0.0.1, where it listens,
// never at whatever answers on ::1.
func TestLoopbackIP(t *testing.T) {
	for in, want := range map[string]string{
		"http://localhost:3030":     "http://127.0.0.1:3030",
		"http://localhost":          "http://127.0.0.1",
		"http://127.0.0.1:3030":     "http://127.0.0.1:3030",
		"http://[::1]:3030":         "http://[::1]:3030",
		"http://mac.tailnet.ts.net": "http://mac.tailnet.ts.net",
	} {
		if got := loopbackIP(in); got != want {
			t.Errorf("loopbackIP(%q) = %q, want %q", in, got, want)
		}
	}
}

// The launch file holds the code, so it does not outlive the browser's
// read of it.
func TestDashboardLaunchFileGoesAway(t *testing.T) {
	old := dashboardLaunchFileLife
	dashboardLaunchFileLife = time.Second
	defer func() { dashboardLaunchFileLife = old }()
	path := filepath.Join(t.TempDir(), "dashboard-open.html")
	if err := localauth.WritePrivate(path, []byte("credential")); err != nil {
		t.Fatal(err)
	}
	removeLaunchFileLater(path)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the launch file is still there")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// `spyder dashboard` shows the daemon the credential and the nonce it just
// wrote, and opens the page at localhost only when passkeys work there.
func TestDashboardTicket(t *testing.T) {
	t.Setenv(paths.DataDirEnv, t.TempDir())
	local := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Enrol string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		nonce, err := localauth.ReadFresh(localauth.EnrolPath(), time.Minute)
		if err != nil || nonce != in.Enrol || r.Header.Get(localauth.Header) != "cred" || r.URL.Path != "/auth/ticket" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ticket": "code", "localhost": local})
	}))
	defer srv.Close()
	t.Setenv(daemonURLEnv, srv.URL)
	hdr := http.Header{localauth.Header: []string{"cred"}}
	target := srv.URL + "/dashboard"

	ticket, open, err := dashboardTicket(target, hdr)
	if want := strings.Replace(target, "127.0.0.1", "localhost", 1); err != nil || ticket != "code" || open != want {
		t.Errorf("got %q %q %v, want the page at %s", ticket, open, err, want)
	}
	local = false
	if _, open, err := dashboardTicket(target, hdr); err != nil || open != target {
		t.Errorf("got %q %v, want %s", open, err, target)
	}
	if _, _, err := dashboardTicket(target, http.Header{}); err == nil || !strings.Contains(err.Error(), "did not accept") {
		t.Errorf("a refusal says %v", err)
	}
}
