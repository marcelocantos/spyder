// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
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
idle halt) need this Mac's owner. This command asks the daemon for a
code that works once and for a minute, and opens the page with it; the
page swaps it for a session of its own, which lasts until it has not been
used for 30 days. The page never sees the local credential.

For ten minutes the page also offers to set up a passkey, which unlocks
that browser from then on without this command.
`

// dashboardLaunchFile is the page `spyder dashboard` opens, which sends
// the browser on to the dashboard with the one-time code. Going through a
// file keeps the code out of the argument list of the process that opens
// the browser, which every account on this Mac can read. The file sits
// beside the credential, with the same mode, and goes away
// dashboardLaunchFileLife after it is written (or is replaced by the next
// run, whichever is first).
func dashboardLaunchFile() string {
	return filepath.Join(paths.Base(), "dashboard-open.html")
}

// dashboardLaunchFileLife is how long the launch file stays: the browser
// reads it within a second or two of `open`.
var dashboardLaunchFileLife = 20 * time.Second

// removeLaunchFileLater deletes path after dashboardLaunchFileLife, from a
// process of its own so the command can return at once.
func removeLaunchFileLater(path string) {
	cmd := exec.Command("/bin/sh", "-c", `sleep "$1"; rm -f -- "$2"`, "sh",
		fmt.Sprint(int(dashboardLaunchFileLife.Seconds())), path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		// Better to delete it now than to leave the code in a page.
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
	ticket, target, err := dashboardTicket(target, hdr)
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder dashboard: %v", err)
	}
	page, err := dashboardLaunchPage(target, ticket)
	if err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder dashboard: %v", err)
	}
	path := dashboardLaunchFile()
	if err := localauth.WritePrivate(path, page); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder dashboard: %v", err)
	}
	if err := exec.Command("open", path).Run(); err != nil {
		_ = os.Remove(path)
		cliexit.Errorf(cliexit.ExitGeneric, "spyder dashboard: open the browser: %v", err)
	}
	removeLaunchFileLater(path)
	fmt.Printf("opened %s as this Mac's owner\n", target)
}

// dashboardTicket asks the daemon for a one-time code, and returns it with
// the address to open: target, at localhost when passkeys work there. It
// leaves a nonce in the enrolment file and shows the daemon the same one,
// which proves that this command writes the owner's files; the page may
// then register a passkey.
func dashboardTicket(target string, hdr http.Header) (ticket, open string, err error) {
	nonce, err := localauth.NewSecret()
	if err != nil {
		return "", "", err
	}
	if err := localauth.WritePrivate(localauth.EnrolPath(), []byte(nonce+"\n")); err != nil {
		return "", "", err
	}
	body, err := json.Marshal(map[string]string{"enrol": nonce})
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	base := daemonBaseURL()
	resp, err := postWithAutostart(ctx, base+"/auth/ticket", body, hdr)
	if err != nil {
		return "", "", &daemonError{ErrorMessage: fmt.Sprintf("the daemon at %s did not answer: %v", base, err)}
	}
	defer resp.Body.Close()
	var out struct {
		Ticket    string `json:"ticket"`
		Localhost bool   `json:"localhost"`
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", "", &daemonError{StatusCode: resp.StatusCode, ErrorMessage: "the daemon at " + base + " is older than this command. Restart it, then run this again"}
	case resp.StatusCode == http.StatusForbidden:
		return "", "", &daemonError{StatusCode: resp.StatusCode, ErrorMessage: "the daemon at " + base + " did not accept the credential in " + localauth.Path() + ". If the credential was replaced, restart the daemon"}
	case resp.StatusCode != http.StatusOK:
		return "", "", &daemonError{StatusCode: resp.StatusCode, ErrorMessage: "the daemon at " + base + " answered " + resp.Status}
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Ticket == "" {
		return "", "", &daemonError{ErrorMessage: "the daemon at " + base + " gave no code"}
	}
	if out.Localhost {
		u, err := url.Parse(target)
		if err != nil {
			return "", "", err
		}
		u.Host = net.JoinHostPort("localhost", u.Port())
		target = u.String()
	}
	return out.Ticket, target, nil
}

// dashboardLaunchPage is a page that replaces itself with the dashboard,
// the one-time code in the fragment. json.Marshal escapes <, > and &, so the
// URL cannot end the script.
func dashboardLaunchPage(target, ticket string) ([]byte, error) {
	u, err := json.Marshal(target + "#ticket=" + ticket)
	if err != nil {
		return nil, err
	}
	return []byte(`<!DOCTYPE html><meta charset="utf-8"><meta name="referrer" content="no-referrer">` +
		`<title>spyder dashboard</title><script>location.replace(` + string(u) + `)</script>`), nil
}
