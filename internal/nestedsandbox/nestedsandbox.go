// Copyright 2027 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package nestedsandbox lets tests run inside a macOS sandbox, such as the
// write guard agents' commands run under. macOS does not nest sandboxes, so a
// program that starts its own fails there, and set-uid programs such as ps
// cannot run at all.
package nestedsandbox

import (
	"os/exec"
	"runtime"
	"sync"

	"github.com/chromedp/chromedp"
)

// Active reports whether this process is already inside a macOS sandbox. It
// asks the system, by applying a sandbox that allows everything.
var Active = sync.OnceValue(func() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	const probe = "/usr/bin/sandbox-exec"
	if _, err := exec.LookPath(probe); err != nil {
		return false
	}
	return exec.Command(probe, "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil
})

// ChromeOptions returns chromedp's default options for a test browser. Chrome
// keeps its own sandbox except inside another one, where it could not start;
// the outer sandbox still confines it.
func ChromeOptions() []chromedp.ExecAllocatorOption {
	return chromeOptions(Active())
}

func chromeOptions(nested bool) []chromedp.ExecAllocatorOption {
	opts := append([]chromedp.ExecAllocatorOption(nil), chromedp.DefaultExecAllocatorOptions[:]...)
	if nested {
		opts = append(opts, chromedp.NoSandbox)
	}
	return opts
}
