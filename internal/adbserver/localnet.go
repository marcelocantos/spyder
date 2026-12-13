// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

// Local Network access for the adb server (🎯T196.1).
//
// macOS denies a process Local Network access unless the process it is
// charged to (its "responsible" process) holds the permission, and the
// denial looks like "No route to host". The adb server is charged to
// whichever client happened to start it: a T3 shell, Unity, a terminal,
// or Spyder. One started by the wrong client, or one that predates the
// grant, cannot attach a phone over Wi-Fi however long it runs.
//
// Spyder's own mDNS browse found the phone, so Spyder holds the
// permission. When the adb server gets no route to an endpoint that
// Spyder itself reaches, Spyder records the fault (spyder doctor reads
// it), waits until no reservation, standing-order check or device change
// is under way, and stops the server. The supervisor then starts it
// again with `adb start-server`, so the new server is charged to Spyder.
// Spyder's Developer ID signature keeps its identity, and so its grant,
// across upgrades.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/paths"
)

// Local Network states.
const (
	LocalNetOK = "ok"
	// The adb server has no route to a phone Spyder reaches.
	LocalNetServerDenied = "adb_server_denied"
	// Neither Spyder nor the adb server reaches the phone.
	LocalNetHostDenied = "host_unreachable"
)

const (
	localNetFile  = "adb-local-network.json"
	reachTimeout  = 1500 * time.Millisecond
	healInterval  = 30 * time.Minute
	stateRefresh  = time.Minute
	lsofTimeout   = 2 * time.Second
	settingsPath  = "System Settings › Privacy & Security › Local Network"
	ownerRecovery = "turn on \"spyder\" (and \"adb\" if listed) in " + settingsPath + ", then run `adb kill-server`"
)

// idlePoll is how often a pending restart re-checks for idle (a var so
// tests can shorten it).
var idlePoll = 15 * time.Second

// LocalNetwork is the adb server's Local Network state, as Spyder last
// saw it. spyder doctor reads it from adb-local-network.json.
type LocalNetwork struct {
	State       string    `json:"state"`
	Detail      string    `json:"detail,omitempty"`
	Device      string    `json:"device,omitempty"`
	Endpoint    string    `json:"endpoint,omitempty"`
	ServerPID   int       `json:"server_pid,omitempty"`
	ChargedTo   string    `json:"charged_to,omitempty"` // the server's responsible process
	WaitingFor  string    `json:"waiting_for,omitempty"`
	LastRestart time.Time `json:"last_restart,omitzero"`
	Since       time.Time `json:"since"`
	Checked     time.Time `json:"checked"`
}

var localNet struct {
	sync.Mutex
	st    LocalNetwork
	saved time.Time
	heal  chan struct{}
}

func init() { localNet.heal = make(chan struct{}, 1) }

func localNetPath() string { return filepath.Join(paths.Base(), localNetFile) }

// LoadLocalNetwork reads the state the daemon last recorded.
func LoadLocalNetwork() (LocalNetwork, error) {
	var st LocalNetwork
	b, err := os.ReadFile(localNetPath())
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

// update applies f to the state and persists it when it changed, or
// when the last write is older than stateRefresh.
func updateLocalNet(f func(*LocalNetwork)) LocalNetwork {
	localNet.Lock()
	defer localNet.Unlock()
	before := localNet.st
	f(&localNet.st)
	now := time.Now()
	localNet.st.Checked = now
	if localNet.st.State != before.State {
		localNet.st.Since = now
	}
	changed := localNet.st.State != before.State || localNet.st.Detail != before.Detail ||
		localNet.st.ServerPID != before.ServerPID || localNet.st.WaitingFor != before.WaitingFor
	if changed || now.Sub(localNet.saved) >= stateRefresh {
		if b, err := json.MarshalIndent(localNet.st, "", "  "); err == nil {
			path := localNetPath()
			tmp := path + ".tmp"
			if os.WriteFile(tmp, b, 0o600) == nil && os.Rename(tmp, path) == nil {
				localNet.saved = now
			}
		}
	}
	return localNet.st
}

// serverPID returns the process listening on the adb server's port.
func serverPID(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), lsofTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-t", "-iTCP:"+port, "-sTCP:LISTEN").Output()
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]))
	return pid
}

func chargedToSpyder(path string) bool {
	exe, err := os.Executable()
	if err != nil || path == "" {
		return false
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return path == exe
}

// noteNoRoute classifies an endpoint the adb server got no route to and
// returns the reason for the rejection log. It asks the supervisor to
// restart the server when only the server is denied.
func noteNoRoute(ctx context.Context, addr, device, endpoint string) string {
	d := net.Dialer{Timeout: reachTimeout}
	conn, dialErr := d.DialContext(ctx, "tcp", endpoint)
	if conn != nil {
		_ = conn.Close()
	}
	pid := serverPID(addr)
	_, charged := responsibleFor(pid)
	server := fmt.Sprintf("the adb server (pid %d, charged to %s)", pid, orUnknown(charged))
	st := updateLocalNet(func(st *LocalNetwork) {
		st.Device, st.Endpoint, st.ServerPID, st.ChargedTo = device, endpoint, pid, charged
		switch {
		case dialErr != nil:
			st.State = LocalNetHostDenied
			st.WaitingFor = ""
			st.Detail = fmt.Sprintf("neither Spyder nor %s reaches %s, which advertises itself on this LAN (%v); "+
				"check that \"spyder\" is on in %s and that the Mac and phone share a network", server, endpoint, dialErr, settingsPath)
		case chargedToSpyder(charged) && !st.LastRestart.IsZero():
			// Spyder already restarted the server under its own
			// identity, and that did not cure it: only the owner can.
			// Stay put; another restart would only drop transports.
			st.State = LocalNetServerDenied
			st.WaitingFor = ""
			st.Detail = fmt.Sprintf("%s has no Local Network access although Spyder reaches %s and started it; %s",
				server, endpoint, ownerRecovery)
		default:
			st.State = LocalNetServerDenied
			st.Detail = fmt.Sprintf("%s has no Local Network access, but Spyder reaches %s; Spyder restarts the server "+
				"under its own identity once no reservation, standing-order check or device change is under way", server, endpoint)
		}
	})
	if st.State == LocalNetServerDenied && !strings.Contains(st.Detail, ownerRecovery) {
		select {
		case localNet.heal <- struct{}{}:
		default:
		}
	}
	return st.Detail
}

// noteReachable records a verified wireless attachment.
func noteReachable(device, endpoint string) {
	localNet.Lock()
	prev := localNet.st.State
	localNet.Unlock()
	if prev == "" || prev == LocalNetOK {
		return
	}
	updateLocalNet(func(st *LocalNetwork) {
		*st = LocalNetwork{State: LocalNetOK, Device: device, Endpoint: endpoint, LastRestart: st.LastRestart,
			ServerPID: serverPID(DefaultAddr)}
		_, st.ChargedTo = responsibleFor(st.ServerPID)
	})
	slog.Info("adb server: Local Network access restored", "device", device, "endpoint", endpoint)
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown process"
	}
	return s
}

// heal stops a server that lacks Local Network access once the host is
// idle; Run's restart path starts the replacement as Spyder. It never
// interrupts a reservation, a standing-order check or a device change.
func (s *Supervisor) heal(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-localNet.heal:
		}
		localNet.Lock()
		last := localNet.st.LastRestart
		localNet.Unlock()
		if wait := healInterval - time.Since(last); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
		for ctx.Err() == nil {
			why := s.idle()
			if why == "" {
				break
			}
			updateLocalNet(func(st *LocalNetwork) { st.WaitingFor = why })
			select {
			case <-ctx.Done():
				return
			case <-time.After(idlePoll):
			}
		}
		localNet.Lock()
		denied := localNet.st.State == LocalNetServerDenied
		localNet.Unlock()
		if !denied || ctx.Err() != nil {
			continue
		}
		pid := serverPID(s.addr)
		_, charged := responsibleFor(pid)
		updateLocalNet(func(st *LocalNetwork) { st.WaitingFor = ""; st.LastRestart = time.Now() })
		slog.Warn("adb server: restarting under Spyder to regain Local Network access", "pid", pid, "charged_to", charged)
		s.healing.Store(true)
		if _, err := run(ctx, s.adb, "kill-server"); err != nil {
			s.healing.Store(false)
			slog.Warn("adb server: kill-server for Local Network access failed", "error", err)
		}
	}
}

// ServerCharge names the live adb server and the process macOS charges
// its Local Network access to.
func ServerCharge() (pid int, chargedTo string) {
	pid = serverPID(DefaultAddr)
	_, chargedTo = responsibleFor(pid)
	return pid, chargedTo
}
