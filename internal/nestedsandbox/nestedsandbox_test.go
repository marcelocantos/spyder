// Copyright 2027 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package nestedsandbox

import (
	"os/exec"
	"runtime"
	"testing"

	"github.com/chromedp/chromedp"
)

// Chrome gives up its own sandbox only when it is inside another one.
func TestChromeKeepsItsSandboxOutsideAnother(t *testing.T) {
	base := len(chromedp.DefaultExecAllocatorOptions)
	if got := len(chromeOptions(false)); got != base {
		t.Errorf("not nested: %d options, want the %d defaults", got, base)
	}
	if got := len(chromeOptions(true)); got != base+1 {
		t.Errorf("nested: %d options, want %d", got, base+1)
	}
}

func TestActiveSeesASandbox(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS sandboxes")
	}
	if Active() {
		return // this run is itself the nested case
	}
	// Outside one, the same probe must fail once a sandbox is applied.
	err := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)",
		"/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run()
	if err == nil {
		t.Error("a sandbox inside a sandbox was allowed")
	}
}
