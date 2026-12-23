// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/wedge"
)

func TestDoctorReadsSetupPressureFromSelectedDaemon(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"ios_setup_pressure":[{"device":"lab","stage":"resolver","active":2,"limit":2,"refusals":3}],"owner_gate":"off"}`)
	}))
	defer srv.Close()
	t.Setenv(daemonURLEnv, srv.URL)
	p, gateOff := daemonHealthFindings()
	if len(p) != 1 || p[0].Device != "lab" || p[0].Stage != "resolver" || p[0].Refusals != 3 {
		t.Fatalf("doctor lost setup pressure: %+v", p)
	}
	// The daemon's gate being off is a doctor finding too.
	if !gateOff {
		t.Fatal("doctor did not see the daemon's owner gate is off")
	}
	if !(doctorReport{OwnerGateOff: true}).unfixed() {
		t.Fatal("an owner gate that is off does not fail doctor")
	}
}

// A live grant for the old helper fails doctor and names the one-time
// command; a missing current grant is shown with the same command.
func TestDoctorReportsSudoGrants(t *testing.T) {
	legacy := doctorReport{SudoGrants: &wedge.SudoGrants{LegacyHelper: wedge.GrantPresent, LegacyHelperPath: "/opt/homebrew/bin/spyder-killusbmuxd", Recovery: wedge.GrantAbsent}}
	if !legacy.unfixed() {
		t.Fatal("a live legacy grant does not fail doctor")
	}
	out := captureStdout(t, func() { printDoctorReport(legacy) })
	for _, want := range []string{"/opt/homebrew/bin/spyder-killusbmuxd", "become root", "spyder doctor --install-sudoers", "no passwordless sudo grant"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output lacks %q:\n%s", want, out)
		}
	}
	fine := doctorReport{SudoGrants: &wedge.SudoGrants{LegacyHelper: wedge.GrantAbsent, Recovery: wedge.GrantPresent, Source: "sudo -n -l"}}
	if fine.unfixed() {
		t.Fatal("current grant only fails doctor")
	}
	if out := captureStdout(t, func() { printDoctorReport(fine) }); !strings.Contains(out, "✓ sudo") {
		t.Errorf("doctor does not confirm the current grant:\n%s", out)
	}
}

// The install script gets the content on stdin, writes it only inside
// the root-owned sudoers.d, and removes the staged file on any failure.
func TestInstallSudoersScriptKeepsContentOutOfUserDirs(t *testing.T) {
	s := installSudoersScript("/etc/sudoers.d/spyder-killusbmuxd.new", "/etc/sudoers.d/spyder-killusbmuxd")
	for _, want := range []string{`cat > "/etc/sudoers.d/spyder-killusbmuxd.new"`, `visudo -c -f "/etc/sudoers.d/spyder-killusbmuxd.new"`, `mv -f "/etc/sudoers.d/spyder-killusbmuxd.new" "/etc/sudoers.d/spyder-killusbmuxd"`, "trap", "set -e"} {
		if !strings.Contains(s, want) {
			t.Errorf("install script lacks %q: %s", want, s)
		}
	}
	if strings.Contains(s, "/tmp") || strings.Contains(s, "/var/folders") || strings.Contains(s, "install -m") {
		t.Errorf("install script reads a file outside sudoers.d: %s", s)
	}
}
