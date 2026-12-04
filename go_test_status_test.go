// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 🎯T264 / audit T4: go test exits 0 when every selected test skips.
// The report must not record that as a pass of the one-way simulation,
// and a skipped Wi-Fi toggle or a skipped Chrome DOM check is not a pass.
func TestGoTestStatus_SkipIsNotAPass(t *testing.T) {
	dir := t.TempDir()
	allSkip := filepath.Join(dir, "all-skip.json")
	os.WriteFile(allSkip, []byte(`{"Action":"skip","Package":"github.com/marcelocantos/spyder/internal/lanprobe","Test":"TestProbeAndroid_Live","Elapsed":0}
{"Action":"skip","Package":"github.com/marcelocantos/spyder/internal/lanprobe","Test":"TestProbeAndroidOneWay_Live","Elapsed":0}
{"Action":"skip","Package":"github.com/marcelocantos/spyder/internal/lanprobe","Test":"TestReconnectAndroid_Live","Elapsed":0}
{"Action":"pass","Package":"github.com/marcelocantos/spyder/internal/lanprobe","Elapsed":0}
`), 0o644)

	cmd := exec.Command("bash", "scripts/go-test-status.sh", allSkip, "TestProbeAndroid_Live", "TestProbeAndroidOneWay_Live")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("all-skip json was a pass:\n%s", out)
	}

	oneWay := filepath.Join(dir, "one-way.json")
	os.WriteFile(oneWay, []byte(`{"Action":"pass","Package":"p","Test":"TestProbeAndroid_Live"}
{"Action":"pass","Package":"p","Test":"TestProbeAndroidOneWay_Live"}
{"Action":"skip","Package":"p","Test":"TestReconnectAndroid_Live"}
{"Action":"pass","Package":"p"}
`), 0o644)
	cmd = exec.Command("bash", "scripts/go-test-status.sh", oneWay, "TestProbeAndroid_Live", "TestProbeAndroidOneWay_Live")
	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("finished one-way simulation: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "TestReconnectAndroid_Live") {
		t.Fatalf("skipped Wi-Fi toggle not named:\n%s", out)
	}
	if strings.Contains(string(out), "TestProbeAndroidOneWay_Live") {
		t.Fatalf("finished simulation listed as skipped:\n%s", out)
	}

	chrome := filepath.Join(dir, "chrome.json")
	os.WriteFile(chrome, []byte(`{"Action":"pass","Package":"p","Test":"TestClassify"}
{"Action":"skip","Package":"p","Test":"TestDashboard_NetworkTabInRealBrowser"}
{"Action":"pass","Package":"p"}
`), 0o644)
	cmd = exec.Command("bash", "scripts/go-test-status.sh", chrome)
	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("go-unit with a skipped browser test: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "TestDashboard_NetworkTabInRealBrowser") {
		t.Fatalf("skipped DOM check not named:\n%s", out)
	}
}
