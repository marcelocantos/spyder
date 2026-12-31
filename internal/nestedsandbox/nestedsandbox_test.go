// Copyright 2027 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package nestedsandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
)

// Chrome gives up its own sandbox only when it is inside another one. A stand-in
// for Chrome records the command line chromedp really builds.
func TestChromeKeepsItsSandboxOutsideAnother(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("chromedp drops Chrome's sandbox itself for root")
	}
	for _, nested := range []bool{false, true} {
		dir := t.TempDir()
		args := filepath.Join(dir, "args")
		chrome := filepath.Join(dir, "chrome")
		script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + args + "'\nexit 1\n"
		if err := os.WriteFile(chrome, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		alloc, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
			append(chromeOptions(nested), chromedp.ExecPath(chrome))...)
		browser, cancelBrowser := chromedp.NewContext(alloc)
		_, err := chromedp.Run(browser, chromedp.Navigate("about:blank"))
		cancelBrowser()
		cancelAlloc()
		if err == nil {
			t.Fatal("the stand-in ran as a browser")
		}
		got, err := os.ReadFile(args)
		if err != nil {
			t.Fatal(err)
		}
		if dropped := slices.Contains(strings.Fields(string(got)), "--no-sandbox"); dropped != nested {
			t.Errorf("nested=%t: --no-sandbox=%t in %q", nested, dropped, got)
		}
	}
}

func TestClassify(t *testing.T) {
	failed := errors.New("exit status 71")
	for _, c := range []struct {
		name, out   string
		err         error
		nested, bad bool
	}{
		{name: "no sandbox"},
		{name: "nested", out: "sandbox-exec: sandbox_apply: Operation not permitted\n", err: failed, nested: true},
		{name: "bad profile", out: "sandbox-exec: syntax error\n", err: failed, bad: true},
		{name: "program refused", out: "sandbox-exec: execvp() of '/usr/bin/true' failed: Operation not permitted\n", err: failed, bad: true},
		{name: "probe missing", err: exec.ErrNotFound, bad: true},
	} {
		if nested, err := classify(c.out, c.err); nested != c.nested || (err != nil) != c.bad {
			t.Errorf("%s: nested=%t err=%v", c.name, nested, err)
		}
	}
}

// The system's own refusal must be the one classify looks for.
func TestActiveSeesASandbox(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS sandboxes")
	}
	first, firstErr := exec.Command(probe[0], probe[1:]...).CombinedOutput()
	if want := strings.Contains(string(first), "sandbox_apply"); Active() != want {
		t.Fatalf("Active() = %t, but the system says %v: %s", Active(), firstErr, first)
	}
	if Active() {
		return // this run is itself the nested case
	}
	out, err := exec.Command(probe[0], append(slices.Clone(probe[1:3]), probe...)...).CombinedOutput()
	if nested, err := classify(string(out), err); !nested || err != nil {
		t.Errorf("a sandbox inside a sandbox: nested=%t err=%v out=%q", nested, err, out)
	}
}
