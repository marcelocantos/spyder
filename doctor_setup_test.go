// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDoctorReadsSetupPressureFromSelectedDaemon(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"ios_setup_pressure":[{"device":"lab","stage":"resolver","active":2,"limit":2,"refusals":3}]}`)
	}))
	defer srv.Close()
	t.Setenv(daemonURLEnv, srv.URL)
	p := daemonSetupPressure()
	if len(p) != 1 || p[0].Device != "lab" || p[0].Stage != "resolver" || p[0].Refusals != 3 {
		t.Fatalf("doctor lost setup pressure: %+v", p)
	}
}
