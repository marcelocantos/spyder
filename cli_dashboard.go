// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/cliexit"
	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/paths"
)

const dashboardUsage = `spyder dashboard — open the dashboard in the browser as this Mac's owner

The dashboard's reads (devices, battery, app state) need nothing. Its
owner actions (tweaks, Verify answers and re-runs, run details, Wi-Fi,
idle halt) need the local credential. This command opens the page with
the credential in the URL fragment, which the browser never sends to the
daemon, so it reaches no log; the page keeps it for later visits and
takes it out of the address bar at once.
`

// dashboardLaunchFile is the page `spyder dashboard` opens, which sends
// the browser on to the dashboard with the credential. Going through a
// file keeps the credential out of the argument list of the process that
// opens the browser, which every account on this Mac can read. The file
// sits beside the credential, with the same mode, and goes away
// dashboardLaunchFileLife after it is written (or is replaced by the next
// run, whichever is first).
func dashboardLaunchFile() string {
	return filepath.Join(paths.Base(), "dashboard-open.html")
}

// dashboardLaunchFileLife is how long the launch file stays: the browser
// reads it within a second or two of `open`, and the file holds the
// credential for as long as it exists.
var dashboardLaunchFileLife = 20 * time.Second

// removeLaunchFileLater deletes path after dashboardLaunchFileLife, from a
// process of its own so the command can return at once.
func removeLaunchFileLater(path string) {
	cmd := exec.Command("/bin/sh", "-c", `sleep "$1"; rm -f -- "$2"`, "sh",
		fmt.Sprint(int(dashboardLaunchFileLife.Seconds())), path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		// Better to delete it now than to leave the credential in a page.
		time.Sleep(3 * time.Second)
		_ = os.Remove(path)
		return
	}
	_ = cmd.Process.Release()
}

// runDashboard is `spyder dashboard`.
func runDashboard(args []string) {
	if len(args) > 0 {
		fmt.Print(dashboardUsage)
		if args[0] == "--help" || args[0] == "-h" {
			return
		}
		os.Exit(cliexit.ExitUsage)
	}
	target := daemonBaseURL() + dashboard.Path
	hdr, err := localAuthHeader()
	if err != nil {
		fmt.Fprintf(os.Stderr, "spyder dashboard: %v; opening it without the credential, so its owner actions will be refused\n", err)
		if err := exec.Command("open", target).Run(); err != nil {
			cliexit.Errorf(cliexit.ExitGeneric, "spyder dashboard: open %s: %v", target, err)
		}
		return
	}
	page, err := dashboardLaunchPage(target, hdr.Get(localauth.Header))
	if err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder dashboard: %v", err)
	}
	path := dashboardLaunchFile()
	if err := writePrivateFile(path, page); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder dashboard: %v", err)
	}
	if err := exec.Command("open", path).Run(); err != nil {
		_ = os.Remove(path)
		cliexit.Errorf(cliexit.ExitGeneric, "spyder dashboard: open the browser: %v", err)
	}
	removeLaunchFileLater(path)
	fmt.Printf("opened %s as this Mac's owner\n", target)
}

// dashboardLaunchPage is a page that replaces itself with the dashboard,
// the credential in the fragment. json.Marshal escapes <, > and &, so the
// URL cannot end the script.
func dashboardLaunchPage(target, cred string) ([]byte, error) {
	u, err := json.Marshal(target + "#auth=" + cred)
	if err != nil {
		return nil, err
	}
	return []byte(`<!DOCTYPE html><meta charset="utf-8"><meta name="referrer" content="no-referrer">` +
		`<title>spyder dashboard</title><script>location.replace(` + string(u) + `)</script>`), nil
}

// writePrivateFile writes data to path with mode 0600, by way of a file
// in the same directory renamed into place.
func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dashboard-open-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
