// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The launch page carries the credential only in the fragment, cannot be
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
	if !strings.Contains(string(page), `#auth=`+cred+`"`) || strings.Contains(string(page), "?auth=") {
		t.Fatalf("the credential is not (only) in the fragment: %s", page)
	}
	path := filepath.Join(t.TempDir(), "sub", "dashboard-open.html")
	if err := writePrivateFile(path, page); err != nil {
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

// The launch file holds the credential, so it does not outlive the browser's
// read of it.
func TestDashboardLaunchFileGoesAway(t *testing.T) {
	old := dashboardLaunchFileLife
	dashboardLaunchFileLife = time.Second
	defer func() { dashboardLaunchFileLife = old }()
	path := filepath.Join(t.TempDir(), "dashboard-open.html")
	if err := writePrivateFile(path, []byte("credential")); err != nil {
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
