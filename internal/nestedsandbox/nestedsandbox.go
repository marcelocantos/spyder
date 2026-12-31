// Copyright 2027 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package nestedsandbox lets tests run inside a macOS sandbox, such as the
// write guard agents' commands run under. macOS does not nest sandboxes, so a
// program that starts its own fails there, and set-uid programs such as ps
// cannot run at all.
package nestedsandbox

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/chromedp/chromedp"
)

// probe applies a sandbox that allows everything.
var probe = []string{"/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true"}

// Active reports whether this process is already inside a macOS sandbox. It
// asks the system, by trying to apply another one. It panics if the answer is
// anything but yes or no, so that a broken probe cannot weaken a test.
var Active = sync.OnceValue(func() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	out, err := exec.Command(probe[0], probe[1:]...).CombinedOutput()
	nested, err := classify(string(out), err)
	if err != nil {
		panic(err)
	}
	return nested
})

// classify reads the probe's result. Only the kernel's refusal to apply a
// second sandbox means nested; any other failure is an error.
func classify(out string, err error) (nested bool, _ error) {
	switch {
	case err == nil:
		return false, nil
	case strings.Contains(out, "sandbox_apply: Operation not permitted"):
		return true, nil
	default:
		return false, fmt.Errorf("nestedsandbox: cannot tell whether a sandbox is active: %w: %s", err, out)
	}
}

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
