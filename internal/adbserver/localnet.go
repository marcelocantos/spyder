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
// permission. Evidence is kept per endpoint. When the adb server gets no
// route to an endpoint Spyder itself reaches, the endpoint is
// "suspected"; it is "confirmed" only after repeated failures on the
// same server over a while, and never while that server reaches another
// phone over Wi-Fi (then its permission is not the fault). A confirmed
// fault asks the supervisor to restart the server: it takes every
// barrier (QuiesceFunc), checks the server is still the one at fault,
// records the restart, and stops it; the supervisor starts the
// replacement with `adb start-server`, so it is charged to Spyder.
// Spyder's Developer ID signature keeps its identity, and so its grant,
// across upgrades. At most one restart a day; if the server Spyder
// started is still denied, only the owner can fix it, and doctor says
// how.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/boundedexec"
	"github.com/marcelocantos/spyder/internal/paths"
)

// Overall Local Network states.
const (
	LocalNetOK = "ok"
	// Some endpoint failed in a way that may be a permission fault.
	LocalNetSuspected = "suspected"
	// Confirmed: the adb server has no route to a phone Spyder reaches.
	LocalNetServerDenied = "adb_server_denied"
	// Neither Spyder nor the adb server reaches an advertised phone.
	LocalNetHostDenied = "host_unreachable"
)

// Per-endpoint states.
const (
	EndpointSuspected   = "suspected"
	EndpointConfirmed   = "confirmed"
	EndpointUnreachable = "host_unreachable"
)

const (
	localNetFile    = "adb-local-network.json"
	reachTimeout    = 1500 * time.Millisecond
	confirmFailures = 3
	confirmWindow   = 30 * time.Second
	restartCap      = 24 * time.Hour
	evidenceMaxAge  = 10 * time.Minute
	stateRefresh    = time.Minute
	lsofTimeout     = 2 * time.Second
	pidCacheTTL     = 5 * time.Second
	settingsPath    = "System Settings › Privacy & Security › Local Network"
	ownerRecovery   = "turn on \"spyder\" (and \"adb\" if listed) in " + settingsPath + ", then run `adb kill-server`"
)

// Seams for tests.
var (
	idlePoll    = 15 * time.Second
	chargeOf    = responsibleFor
	chargeKnown = responsibilityKnown
	serverPIDOf = serverPID
	dialer      = func(ctx context.Context, endpoint string) error {
		d := net.Dialer{Timeout: reachTimeout}
		c, err := d.DialContext(ctx, "tcp", endpoint)
		if c != nil {
			_ = c.Close()
		}
		return err
	}
)

// EndpointEvidence is what Spyder has seen of one advertised endpoint
// the adb server could not attach.
type EndpointEvidence struct {
	Device       string    `json:"device"`
	Endpoint     string    `json:"endpoint"`
	State        string    `json:"state"`
	ServerPID    int       `json:"server_pid"`
	Failures     int       `json:"failures"`
	FirstFailure time.Time `json:"first_failure"`
	LastFailure  time.Time `json:"last_failure"`
	SpyderError  string    `json:"spyder_error,omitempty"`
}

// LocalNetwork is the adb server's Local Network state, as Spyder last
// saw it. spyder doctor reads it from adb-local-network.json.
type LocalNetwork struct {
	State     string `json:"state"`
	Detail    string `json:"detail,omitempty"`
	ServerPID int    `json:"server_pid,omitempty"`
	ChargedTo string `json:"charged_to,omitempty"` // the server's responsible process
	// ReachedBy is the last server pid that verified a Wi-Fi attachment.
	ReachedBy int                          `json:"reached_by,omitempty"`
	Endpoints map[string]*EndpointEvidence `json:"endpoints,omitempty"`
	// AutoRecovery is "" while Spyder may restart the server itself, or
	// why it will not.
	AutoRecovery   string    `json:"auto_recovery,omitempty"`
	WaitingFor     string    `json:"waiting_for,omitempty"`
	LastRestart    time.Time `json:"last_restart,omitzero"`
	LastRestartPID int       `json:"last_restart_pid,omitempty"`
	// FaultPID is the server pid the confirmed evidence was gathered
	// on; only that server may be restarted for it.
	FaultPID int `json:"fault_pid,omitempty"`
	// RecordError is set while Spyder cannot read or write this record;
	// it cannot keep its restart history, so it does not restart.
	RecordError string    `json:"record_error,omitempty"`
	Since       time.Time `json:"since"`
	Checked     time.Time `json:"checked"`
}

var localNet struct {
	sync.Mutex
	st     LocalNetwork
	loaded bool
	saved  time.Time
	heal   chan struct{}
	pid    int
	pidAt  time.Time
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

// updateLocalNet applies f under the lock, recomputes the overall state
// and persists it when it changed or the last write is stale. The
// restart history survives a daemon restart: it is read back once.
func updateLocalNet(f func(*LocalNetwork)) LocalNetwork {
	st, _ := recordLocalNet(f, false)
	return st
}

// recordLocalNet is updateLocalNet that, with force, always writes and
// reports whether the record reached disk. An unreadable history counts
// as a restart just now: unknown history must not permit a restart.
func recordLocalNet(f func(*LocalNetwork), force bool) (LocalNetwork, error) {
	localNet.Lock()
	defer localNet.Unlock()
	if !localNet.loaded {
		localNet.loaded = true
		old, err := LoadLocalNetwork()
		switch {
		case err == nil:
			localNet.st.LastRestart, localNet.st.LastRestartPID = old.LastRestart, old.LastRestartPID
		case !errors.Is(err, os.ErrNotExist):
			localNet.st.LastRestart = time.Now()
			slog.Warn("adb server: Local Network record unreadable; no automatic restart for a day", "error", err)
		}
	}
	before, _ := json.Marshal(withoutClock(localNet.st))
	prevState := localNet.st.State
	f(&localNet.st)
	now := time.Now()
	summarise(&localNet.st, now)
	localNet.st.Checked = now
	if localNet.st.State != prevState {
		localNet.st.Since = now
	}
	after, _ := json.Marshal(withoutClock(localNet.st))
	var werr error
	if force || localNet.st.RecordError != "" || string(before) != string(after) || now.Sub(localNet.saved) >= stateRefresh {
		werr = writeLocalNet(localNet.st)
		if werr == nil {
			localNet.saved = now
			if localNet.st.RecordError != "" {
				localNet.st.RecordError = ""
				summarise(&localNet.st, now)
				werr = writeLocalNet(localNet.st)
			}
		}
		if werr != nil && localNet.st.RecordError == "" {
			localNet.st.RecordError = werr.Error()
			summarise(&localNet.st, now)
		}
	}
	return cloneLocalNet(localNet.st), werr
}

var writeLocalNet = func(st LocalNetwork) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	path := localNetPath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func withoutClock(st LocalNetwork) LocalNetwork {
	st.Checked, st.Since = time.Time{}, time.Time{}
	return st
}

func cloneLocalNet(st LocalNetwork) LocalNetwork {
	eps := make(map[string]*EndpointEvidence, len(st.Endpoints))
	for k, v := range st.Endpoints {
		c := *v
		eps[k] = &c
	}
	st.Endpoints = eps
	return st
}

// summarise derives the overall state, its detail and whether Spyder
// may restart the server, from the per-endpoint evidence.
func summarise(st *LocalNetwork, now time.Time) {
	for k, ev := range st.Endpoints {
		// Evidence belongs to the server it was gathered on; a
		// replacement starts clean.
		if now.Sub(ev.LastFailure) > evidenceMaxAge || ev.ServerPID != st.ServerPID {
			delete(st.Endpoints, k)
		}
	}
	var confirmed, unreachable, suspected []*EndpointEvidence
	for _, k := range slices.Sorted(maps.Keys(st.Endpoints)) {
		switch ev := st.Endpoints[k]; ev.State {
		case EndpointConfirmed:
			confirmed = append(confirmed, ev)
		case EndpointUnreachable:
			unreachable = append(unreachable, ev)
		default:
			suspected = append(suspected, ev)
		}
	}
	server := serverName(st.ServerPID, st.ChargedTo)
	ownerMust := chargedToSpyder(st.ChargedTo) && st.LastRestartPID != 0 && st.ServerPID != st.LastRestartPID
	st.AutoRecovery = ""
	switch {
	case st.RecordError != "":
		st.AutoRecovery = "Spyder cannot keep its restart record (" + st.RecordError + "), so it will not restart the adb server on its own"
	case st.ServerPID == 0:
		st.AutoRecovery = "Spyder cannot tell which process is the adb server, so it will not restart it on its own"
	case !chargeKnown():
		st.AutoRecovery = "this macOS does not say which process the adb server's Local Network access is charged to, so Spyder will not restart it on its own"
	case st.ChargedTo == "":
		st.AutoRecovery = "Spyder cannot tell which process the adb server is charged to, so it will not restart it on its own"
	case ownerMust:
		st.AutoRecovery = "Spyder already restarted the adb server and the one it started is still denied"
	case !st.LastRestart.IsZero() && now.Sub(st.LastRestart) < restartCap:
		st.AutoRecovery = fmt.Sprintf("Spyder restarted the adb server at %s and restarts it at most once a day", st.LastRestart.Format(time.RFC3339))
	}
	switch {
	case len(confirmed) > 0:
		ev := confirmed[0]
		st.State = LocalNetServerDenied
		st.FaultPID = ev.ServerPID
		switch {
		case ownerMust:
			st.Detail = fmt.Sprintf("%s has no Local Network access although Spyder reaches %s (%s) and started it; %s",
				server, ev.Endpoint, ev.Device, ownerRecovery)
		case st.AutoRecovery != "":
			st.Detail = fmt.Sprintf("%s has no Local Network access, but Spyder reaches %s (%s); %s: %s",
				server, ev.Endpoint, ev.Device, st.AutoRecovery, ownerRecovery)
		default:
			st.Detail = fmt.Sprintf("%s has no Local Network access, but Spyder reaches %s (%s); Spyder restarts the server "+
				"under its own identity once no device is reserved, streamed, recorded or changing", server, ev.Endpoint, ev.Device)
		}
	case len(unreachable) > 0:
		ev := unreachable[0]
		st.State = LocalNetHostDenied
		st.Detail = hostDeniedDetail(server, ev)
	case len(suspected) > 0:
		ev := suspected[0]
		st.State = LocalNetSuspected
		why := "not yet confirmed"
		if st.ReachedBy != 0 && st.ReachedBy == ev.ServerPID {
			why = "this server reaches other phones over Wi-Fi, so its permission is probably not the cause"
		}
		st.Detail = fmt.Sprintf("suspected: %s has no route to %s (%s) although Spyder reaches it (%d failure(s); %s)",
			server, ev.Endpoint, ev.Device, ev.Failures, why)
	default:
		st.State = LocalNetOK
		st.Detail = ""
	}
	if st.State != LocalNetServerDenied {
		st.WaitingFor = ""
		st.FaultPID = 0
	}
}

func serverName(pid int, chargedTo string) string {
	return fmt.Sprintf("the adb server (pid %d, charged to %s)", pid, orUnknown(chargedTo))
}

// hostDeniedDetail is what to do about an endpoint nothing on this Mac reaches.
func hostDeniedDetail(server string, ev *EndpointEvidence) string {
	return fmt.Sprintf("neither Spyder nor %s reaches %s (%s), which advertises itself on this LAN (%s); "+
		"check that \"spyder\" is on in %s and that the Mac and phone share a network",
		server, ev.Endpoint, ev.Device, ev.SpyderError, settingsPath)
}

// serverPID returns the process listening on the adb server's port.
func serverPID(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	out, err := boundedexec.Output(context.Background(), lsofTimeout, "lsof", "-nP", "-t", "-iTCP:"+port, "-sTCP:LISTEN")
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]))
	return pid
}

// cachedServerPID spares the per-pass verification an lsof each time.
func cachedServerPID(addr string) int {
	localNet.Lock()
	pid, at := localNet.pid, localNet.pidAt
	localNet.Unlock()
	if pid != 0 && time.Since(at) < pidCacheTTL {
		return pid
	}
	pid = serverPIDOf(addr)
	localNet.Lock()
	localNet.pid, localNet.pidAt = pid, time.Now()
	localNet.Unlock()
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

// noteNoRoute records one "No route to host" from adb connect and returns
// the reason for the rejection log. Only a confirmed fault asks the
// supervisor for a restart; one transient failure never does.
func noteNoRoute(ctx context.Context, addr, device, endpoint string) (string, recovery) {
	dialErr := dialer(ctx, endpoint)
	pid := cachedServerPID(addr)
	_, charged := chargeOf(pid)
	now := time.Now()
	st := updateLocalNet(func(st *LocalNetwork) {
		st.ServerPID, st.ChargedTo = pid, charged
		if st.Endpoints == nil {
			st.Endpoints = map[string]*EndpointEvidence{}
		}
		ev := st.Endpoints[endpoint]
		if ev == nil || ev.ServerPID != pid || ev.Device != device {
			ev = &EndpointEvidence{Device: device, Endpoint: endpoint, ServerPID: pid, FirstFailure: now}
			st.Endpoints[endpoint] = ev
		}
		if dialErr != nil {
			if ev.State != EndpointUnreachable {
				ev.Failures, ev.FirstFailure = 0, now
			}
			ev.State, ev.SpyderError = EndpointUnreachable, dialErr.Error()
		} else {
			if ev.State == EndpointUnreachable {
				ev.Failures, ev.FirstFailure = 0, now
			}
			ev.SpyderError = ""
			ev.State = EndpointSuspected
		}
		ev.Failures++
		ev.LastFailure = now
		if ev.State == EndpointSuspected && pid != 0 && ev.Failures >= confirmFailures &&
			ev.LastFailure.Sub(ev.FirstFailure) >= confirmWindow && st.ReachedBy != pid {
			ev.State = EndpointConfirmed
		}
	})
	if st.State == LocalNetServerDenied && st.AutoRecovery == "" {
		select {
		case localNet.heal <- struct{}{}:
		default:
		}
	}
	ev := st.Endpoints[endpoint]
	switch ev.State {
	case EndpointConfirmed:
		if st.AutoRecovery != "" {
			return st.Detail, recoverMacPermission
		}
		return st.Detail, recoverMacRestart
	case EndpointUnreachable:
		// This phone's own diagnosis: st.Detail may describe another's.
		return hostDeniedDetail(serverName(pid, charged), ev), recoverMacNetwork
	}
	return fmt.Sprintf("suspected: the adb server (pid %d, charged to %s) has no route to %s although Spyder reaches it (%d failure(s))",
		pid, orUnknown(charged), endpoint, ev.Failures), recoverWait
}

// noteReachable records a verified wireless attachment: that phone's
// evidence is cleared, and the server is known to reach the LAN. Other
// phones' evidence stands.
func noteReachable(device, endpoint string) {
	clearBlocked(device)
	pid := cachedServerPID(DefaultAddr)
	localNet.Lock()
	stale := localNet.st.ReachedBy != pid
	for k, ev := range localNet.st.Endpoints {
		if k == endpoint || ev.Device == device {
			stale = true
		}
	}
	localNet.Unlock()
	if !stale {
		return
	}
	_, charged := chargeOf(pid)
	st := updateLocalNet(func(st *LocalNetwork) {
		st.ReachedBy, st.ServerPID, st.ChargedTo = pid, pid, charged
		for k, ev := range st.Endpoints {
			if k == endpoint || ev.Device == device {
				delete(st.Endpoints, k)
			}
		}
	})
	slog.Info("adb server reaches the LAN", "device", device, "endpoint", endpoint, "server_pid", pid, "state", st.State)
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown process"
	}
	return s
}

// heal restarts a server with a confirmed fault. It holds every barrier
// (Quiesce) from its last check through the restart, never touches a
// server other than the one at fault, and records each restart before
// making it, so a crash cannot lose the history.
func (s *Supervisor) heal(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-localNet.heal:
		}
		for ctx.Err() == nil {
			st := updateLocalNet(func(*LocalNetwork) {})
			if st.State != LocalNetServerDenied || st.AutoRecovery != "" {
				break
			}
			busy := s.quiesceAndRestart(ctx, st.FaultPID)
			if busy == "" {
				break
			}
			updateLocalNet(func(st *LocalNetwork) { st.WaitingFor = busy })
			select {
			case <-ctx.Done():
				return
			case <-time.After(idlePoll):
			}
		}
	}
}

// quiesceAndRestart takes the barriers and restarts the server at fault,
// or returns what is busy. The barriers are released however it ends,
// panics included.
func (s *Supervisor) quiesceAndRestart(ctx context.Context, faultPID int) (busy string) {
	release, busy := s.quiesce()
	if release == nil {
		if busy == "" {
			busy = "the barriers were refused without a reason"
		}
		return busy
	}
	defer release()
	s.restartAtFault(ctx, faultPID)
	return ""
}

// killSettle is how long a server may take to be gone after a kill-server
// that reported an error.
var killSettle = 2 * time.Second

// restartAtFault stops the server if it is still faultPID, under the
// caller's barriers, and waits for the supervisor's replacement.
func (s *Supervisor) restartAtFault(ctx context.Context, faultPID int) {
	pid := serverPIDOf(s.addr)
	if pid == 0 || pid != faultPID {
		slog.Info("adb server: replaced since the Local Network fault; not restarting", "fault_pid", faultPID, "pid", pid)
		updateLocalNet(func(st *LocalNetwork) {
			for k, ev := range st.Endpoints {
				if ev.ServerPID == faultPID {
					delete(st.Endpoints, k)
				}
			}
		})
		return
	}
	_, charged := chargeOf(pid)
	if charged == "" {
		slog.Warn("adb server: cannot tell who it is charged to; not restarting", "pid", pid)
		return
	}
	// No record, no restart: the cap depends on it.
	if _, err := recordLocalNet(func(st *LocalNetwork) {
		st.WaitingFor, st.LastRestart, st.LastRestartPID = "", time.Now(), pid
	}, true); err != nil {
		slog.Warn("adb server: cannot record the Local Network restart; not restarting", "error", err)
		return
	}
	slog.Warn("adb server: restarting under Spyder to regain Local Network access", "pid", pid, "charged_to", charged)
	s.healing.Store(true)
	// kill-server ends the process that would answer it, so its reply
	// says nothing either way. The server's pid does: only a server that
	// is still the old one was not stopped.
	if _, err := run(ctx, s.adb, "kill-server"); err != nil {
		for wait := time.Now().Add(killSettle); serverPIDOf(s.addr) == pid && time.Now().Before(wait) && ctx.Err() == nil; {
			time.Sleep(50 * time.Millisecond)
		}
		if serverPIDOf(s.addr) == pid {
			s.healing.Store(false)
			slog.Warn("adb server: kill-server for Local Network access failed", "error", err)
			return
		}
		slog.Info("adb server: kill-server reported an error and the server is gone", "error", err)
	}
	// Keep the barriers until the replacement answers.
	deadline := time.Now().Add(startTimeout)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if s.answers(ctx) && serverPIDOf(s.addr) != pid {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	slog.Warn("adb server: no replacement answered after the Local Network restart", "waited", startTimeout)
}

// ServerCharge names the live adb server and the process macOS charges
// its Local Network access to.
func ServerCharge() (pid int, chargedTo string, known bool) {
	pid = serverPIDOf(DefaultAddr)
	_, chargedTo = chargeOf(pid)
	return pid, chargedTo, chargeKnown()
}

// HostBusy names adb use that a restart would cut and Spyder does not
// track: host forward mappings and adb clients other than Spyder's own.
func HostBusy(ctx context.Context) string {
	var busy []string
	ctx, cancel := context.WithTimeout(ctx, commandTimeout())
	defer cancel()
	// A probe that cannot answer counts as busy: unknown never
	// authorises the restart.
	if out, err := hostCommand(ctx, "adb", "forward", "--list"); err != nil {
		busy = append(busy, "adb forward mappings unknown ("+err.Error()+")")
	} else if n := len(strings.Fields(string(out))) / 3; n > 0 {
		busy = append(busy, fmt.Sprintf("%d adb forward(s)", n))
	}
	if ps, err := hostCommand(ctx, "ps", "-axo", "pid=,ppid=,command="); err != nil || len(ps) == 0 {
		busy = append(busy, fmt.Sprintf("adb clients unknown (ps: %v)", err))
	} else if n := foreignADBClients(string(ps), os.Getpid()); n > 0 {
		busy = append(busy, fmt.Sprintf("%d adb client(s) of other programs", n))
	}
	return strings.Join(busy, ", ")
}

var hostCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// foreignADBClients counts adb client processes not started by self.
// The server itself, and Spyder's own short reads, do not count.
func foreignADBClients(ps string, self int) int {
	n := 0
	for line := range strings.SplitSeq(ps, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		if filepath.Base(f[2]) != "adb" || strings.Contains(line, "fork-server") {
			continue
		}
		if ppid, _ := strconv.Atoi(f[1]); ppid == self {
			continue
		}
		n++
	}
	return n
}
