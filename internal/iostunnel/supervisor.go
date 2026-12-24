// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package iostunnel manages the bundled go-ios tunnel daemon as a
// child process of spyder. The tunnel exposes a TUN endpoint per
// connected iOS-17+ device and a registry HTTP API on
// 127.0.0.1:60105 — the address the in-process goios.Resolver hits
// to look up each device's RSD address.
//
// We start the tunnel in --userspace mode so it doesn't need root —
// userspace mode handles the L3 routing in user space rather than
// installing a kernel TUN device, eliminating any sudo requirement.
// Trade-off: marginally higher per-packet overhead in exchange for
// a vastly simpler deployment story (no system LaunchDaemon, no
// privilege boundary).
//
// The supervisor spawns the subprocess, restarts it on unexpected
// exit, and runs an HTTP liveness probe against the registry to
// catch the "process alive but tunnel info wedged" failure mode
// (🎯T84) — a real symptom seen in the field where the daemon
// responds with `TunnelInfoForDevice: unexpected end of JSON` while
// the subprocess itself stays up indefinitely. On N consecutive
// probe failures the supervisor sends SIGTERM so the existing exit-
// driven restart loop respawns.
package iostunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/danielpaulus/go-ios/ios/tunnel"

	"github.com/marcelocantos/spyder/internal/boundedexec"
	"github.com/marcelocantos/spyder/internal/paths"
)

// Legacy probe tunables retained for test code that still sets them;
// production liveness is health.Supervisor.Alive via ListRunningTunnels.
var (
	HealthProbeInterval         = 10 * time.Second
	HealthProbeFailureThreshold = 3
)

// Supervisor manages an `ios tunnel start --userspace` subprocess.
// Restart/liveness is owned by health.Supervisor.Supervise (🎯T90.5.1) —
// this type does not run its own restartLoop or healthProbe.
type Supervisor struct {
	binPath   string
	probeHost string
	probePort int

	mu  sync.Mutex
	cmd *exec.Cmd
	// adoptedPID is a previous daemon's tunnel this supervisor took over
	// (🎯T236). It is not our child, so it is watched and signalled by pid.
	adoptedPID int
	// released means shutdown left the tunnel running for the next
	// daemon; Stop is then a no-op.
	released bool
	// recordPath is the ownership record (🎯T334): which tunnel this
	// daemon owns, so the next daemon adopts that one and nothing else.
	recordPath string
	// registrySeen is set once this process has observed the registry
	// answering. A child that has not answered yet is still starting
	// (🎯T337); a child that has answered and then stops is replaced.
	registrySeen bool
}

// registryAnswers reports whether the tunnel registry accepted a list
// call. Tests replace it so a delayed answer does not depend on go-ios
// decoding a hand-written HTTP body.
var registryAnswers = func(host string, port int) error {
	_, err := tunnel.ListRunningTunnels(host, port)
	return err
}

// registryStartupBudget is how long Start waits for our own child to
// publish the registry before replacing it. The child is spawned and
// returns before :60105 answers; a second Start in that window used to
// kill it and spawn another (🎯T337).
var (
	registryStartupBudget = 15 * time.Second
	registryStartupPoll   = 100 * time.Millisecond
)

// Process seams for tests.
var (
	listProcs    = psProcs
	pidAlive     = func(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }
	signalPID    = func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }
	portListener = lsofListener
	selfPID      = os.Getpid
)

// lsofListener returns the one process listening on 127.0.0.1:port, or
// an error when there is none or more than one.
func lsofListener(port int) (int, error) {
	out, err := boundedexec.Output(context.Background(), 10*time.Second, "lsof", "-nP", "-t", fmt.Sprintf("-iTCP@127.0.0.1:%d", port), "-sTCP:LISTEN")
	// A listing cut short by the bound must not pass for a sole listener.
	if err != nil && (len(out) == 0 || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, exec.ErrWaitDelay)) {
		return 0, fmt.Errorf("no listener on port %d found: %w", port, err)
	}
	pids := map[string]bool{}
	for _, f := range strings.Fields(string(out)) {
		pids[f] = true
	}
	if len(pids) != 1 {
		return 0, fmt.Errorf("%d listeners on port %d", len(pids), port)
	}
	for p := range pids {
		return strconv.Atoi(p)
	}
	return 0, nil
}

type proc struct {
	PID, PPID int
	Args      []string
}

func psProcs() ([]proc, error) {
	out, err := exec.Command("ps", "-axww", "-o", "pid=,ppid=,command=").Output()
	if err != nil {
		return nil, err
	}
	var ps []proc
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		ps = append(ps, proc{PID: pid, PPID: ppid, Args: f[2:]})
	}
	return ps, nil
}

// isOrphanTunnel reports whether p is an `ios tunnel start --userspace`
// whose parent is launchd. That alone does not make it abandoned: a
// tunnel a running daemon adopted keeps launchd as its parent for as
// long as that daemon owns it (🎯T334). Ownership comes from the
// record, not from the parent.
func isOrphanTunnel(p proc) bool {
	if p.PPID != 1 || len(p.Args) < 4 || filepath.Base(p.Args[0]) != "ios" {
		return false
	}
	return p.Args[1] == "tunnel" && p.Args[2] == "start" && contains(p.Args[3:], "--userspace")
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// ownerRecord says which tunnel a daemon owns (🎯T334). The daemon
// writes it when it starts or adopts a tunnel, keeps it when it leaves
// the tunnel for the next daemon, and removes it when it stops the
// tunnel.
type ownerRecord struct {
	TunnelPID int    `json:"tunnel_pid"`
	DaemonPID int    `json:"daemon_pid"`
	Binary    string `json:"binary"`
}

func (s *Supervisor) readRecord() (ownerRecord, error) {
	var r ownerRecord
	b, err := os.ReadFile(s.recordPath)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("ownership record %s: %w", s.recordPath, err)
	}
	return r, nil
}

// recordMu and a lock file beside the record serialise its writes and
// removals, within this process and across daemons, so a removal for a
// tunnel that just exited (in an outgoing daemon, say) cannot delete
// the record a new Start has written meanwhile.
var recordMu sync.Mutex

func (s *Supervisor) lockRecord() func() {
	recordMu.Lock()
	if err := os.MkdirAll(filepath.Dir(s.recordPath), 0o755); err != nil {
		return recordMu.Unlock
	}
	f, err := os.OpenFile(s.recordPath+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return recordMu.Unlock
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return recordMu.Unlock
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		recordMu.Unlock()
	}
}

func (s *Supervisor) writeRecord(tunnelPID int, binary string) {
	if s.recordPath == "" {
		return
	}
	defer s.lockRecord()()
	b, _ := json.Marshal(ownerRecord{TunnelPID: tunnelPID, DaemonPID: selfPID(), Binary: binary})
	tmp := s.recordPath + ".tmp"
	err := os.MkdirAll(filepath.Dir(s.recordPath), 0o755)
	if err == nil {
		err = os.WriteFile(tmp, b, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, s.recordPath)
	}
	if err != nil {
		// Without the record the next daemon replaces this tunnel
		// instead of adopting it: runners restart, nothing breaks.
		slog.Warn("iostunnel: could not write the ownership record", "path", s.recordPath, "error", err)
	}
}

// clearRecord removes the record if it names tunnelPID.
func (s *Supervisor) clearRecord(tunnelPID int) {
	if s.recordPath == "" {
		return
	}
	defer s.lockRecord()()
	if r, err := s.readRecord(); err == nil && r.TunnelPID == tunnelPID {
		_ = os.Remove(s.recordPath)
	}
}

// daemonRunning reports whether pid is a running spyder process other
// than this one.
func daemonRunning(ps []proc, pid int) bool {
	if pid <= 0 || pid == selfPID() {
		return false
	}
	for _, p := range ps {
		if p.PID == pid {
			return len(p.Args) > 0 && filepath.Base(p.Args[0]) == "spyder"
		}
	}
	return false
}

func findProc(ps []proc, pid int) (proc, bool) {
	for _, p := range ps {
		if p.PID == pid {
			return p, true
		}
	}
	return proc{}, false
}

// AdoptOrphan takes over a tunnel a previous daemon left running for
// its resident runners (🎯T236), and only that one (🎯T334): the
// ownership record must name the process listening on the registry
// port, that process must be an `ios tunnel start --userspace` whose
// parent is launchd, and the daemon that wrote the record must no
// longer be running. A tunnel some running daemon owns is never taken,
// whatever its parent. From then on Alive, Start and Stop treat it as
// this supervisor's tunnel, so an unhealthy one is replaced.
func (s *Supervisor) AdoptOrphan() (pid int, ok bool) {
	if s == nil || !s.RegistryListening() {
		return 0, false
	}
	pid, why := s.adoptable()
	if pid == 0 {
		if why != "" {
			slog.Info("iostunnel: not adopting the running tunnel", "reason", why)
		}
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil || s.adoptedPID != 0 {
		return 0, false
	}
	return s.adoptLocked(pid), true
}

func (s *Supervisor) adoptLocked(pid int) int {
	s.adoptedPID = pid
	bin := ""
	if ps, err := listProcs(); err == nil {
		if p, ok := findProc(ps, pid); ok {
			bin = p.Args[0]
		}
	}
	s.writeRecord(pid, bin)
	slog.Info("iostunnel: adopted the previous daemon's tunnel", "pid", pid, "binary", bin)
	return pid
}

// adoptable returns the recorded tunnel's pid when it may be adopted,
// or 0 and why not.
func (s *Supervisor) adoptable() (int, string) {
	if s.recordPath == "" {
		return 0, "no ownership record path"
	}
	rec, err := s.readRecord()
	if err != nil {
		return 0, "no ownership record: " + err.Error()
	}
	listener, err := portListener(s.probePort)
	if err != nil {
		return 0, err.Error()
	}
	if listener != rec.TunnelPID {
		return 0, fmt.Sprintf("the record names pid %d but pid %d serves the port", rec.TunnelPID, listener)
	}
	ps, err := listProcs()
	if err != nil {
		return 0, "cannot list processes: " + err.Error()
	}
	p, ok := findProc(ps, listener)
	if !ok || !isOrphanTunnel(p) {
		return 0, fmt.Sprintf("pid %d is not a tunnel a daemon left behind", listener)
	}
	if daemonRunning(ps, rec.DaemonPID) {
		return 0, fmt.Sprintf("daemon pid %d still owns it", rec.DaemonPID)
	}
	return listener, ""
}

// portState is what this daemon may do about the registry port.
type portState int

const (
	portFree    portState = iota // nothing answers: start our own
	portAdopt                    // a recorded tunnel whose daemon has gone
	portReplace                  // a tunnel no daemon owns: stop it, start our own
	portBlocked                  // another running process holds it
)

// assessPort decides, without changing anything, what to do about the
// registry port (🎯T334). A recorded tunnel whose daemon has gone is
// adopted. An unrecorded `ios tunnel` with launchd as its parent
// belongs to no one (a crashed dev daemon's, or one started outside
// spyder's record), so it is replaced. A holder with a live parent, or
// a tunnel a running daemon recorded, is left alone, and the error
// names it.
func (s *Supervisor) assessPort() (portState, int, error) {
	if !s.RegistryListening() {
		return portFree, 0, nil
	}
	if pid, _ := s.adoptable(); pid != 0 {
		return portAdopt, pid, nil
	}
	listener, err := portListener(s.probePort)
	if err != nil {
		return portBlocked, 0, fmt.Errorf("iostunnel: %s:%d answers but its holder is unknown (%v); not starting a second tunnel", s.probeHost, s.probePort, err)
	}
	ps, err := listProcs()
	if err != nil {
		return portBlocked, listener, fmt.Errorf("iostunnel: cannot list processes: %w", err)
	}
	p, ok := findProc(ps, listener)
	if ok && isOrphanTunnel(p) {
		if rec, rerr := s.readRecord(); rerr == nil && rec.TunnelPID == listener && daemonRunning(ps, rec.DaemonPID) {
			return portBlocked, listener, fmt.Errorf("iostunnel: %s:%d is held by tunnel pid %d, which running daemon pid %d owns; not starting a second tunnel", s.probeHost, s.probePort, listener, rec.DaemonPID)
		}
		return portReplace, listener, nil
	}
	holder := "a process not in the process list"
	if ok {
		holder = strings.Join(p.Args, " ")
		if pp, found := findProc(ps, p.PPID); found {
			holder += fmt.Sprintf(" (parent pid %d: %s)", p.PPID, strings.Join(pp.Args, " "))
		}
	}
	return portBlocked, listener, fmt.Errorf("iostunnel: %s:%d is held by pid %d, %s; not starting a second tunnel", s.probeHost, s.probePort, listener, holder)
}

// portClaimDisabled is for tests whose fake registry stands in for the
// tunnel they start: that registry is served by the test process, which
// Start would otherwise rightly refuse to compete with.
var portClaimDisabled atomic.Bool

// DisablePortClaimForTest makes Start spawn without checking who serves
// the registry port, and returns the restore.
func DisablePortClaimForTest() (restore func()) {
	old := portClaimDisabled.Swap(true)
	return func() { portClaimDisabled.Store(old) }
}

// PortBlocked reports whether another running process holds the
// registry port, so this daemon can neither adopt nor replace what is
// there and must wait for it to go (🎯T193, 🎯T334).
func (s *Supervisor) PortBlocked() bool {
	st, _, _ := s.assessPort()
	return st == portBlocked
}

// claimPort acts on assessPort: it adopts (adopted is then true), stops
// an unowned tunnel so ours can bind, or returns the blocking holder as
// an error, so the health model shows who holds the port instead of a
// stream of bind failures from tunnels that die on start.
func (s *Supervisor) claimPort(ctx context.Context) (adopted bool, err error) {
	if portClaimDisabled.Load() {
		return false, nil
	}
	st, pid, err := s.assessPort()
	switch st {
	case portAdopt:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.cmd == nil && s.adoptedPID == 0 {
			s.adoptLocked(pid)
		}
		return true, nil
	case portReplace:
		slog.Warn("iostunnel: stopping a tunnel no daemon owns, to run our own", "pid", pid)
		return false, stopAdopted(ctx, pid)
	case portBlocked:
		return false, err
	}
	return false, nil
}

// Release leaves the tunnel running when the daemon exits, because
// resident runners talk to their devices through it (🎯T236). Stop is
// a no-op afterwards.
func (s *Supervisor) Release() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	pid := s.adoptedPID
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	if pid > 0 {
		slog.Info("iostunnel: leaving the tunnel running for the next daemon", "pid", pid)
	}
}

// New returns a Supervisor for the ios binary at binPath. The
// binary isn't invoked until Start. probeHost/probePort target the
// tunnel daemon's registry HTTP endpoint (typically 127.0.0.1:60105);
// pass "" / 0 to use the defaults.
func New(binPath, probeHost string, probePort int) *Supervisor {
	if probeHost == "" {
		probeHost = "127.0.0.1"
	}
	if probePort == 0 {
		probePort = 60105
	}
	return &Supervisor{
		binPath:    binPath,
		probeHost:  probeHost,
		probePort:  probePort,
		recordPath: filepath.Join(paths.Base(), "iostunnel", fmt.Sprintf("owner-%d.json", probePort)),
	}
}

// Name implements health.ManagedProcess (🎯T90.5.1).
func (s *Supervisor) Name() string { return "ios-tunnel" }

// RegistryListening reports whether a tunnel registry is already serving
// this supervisor's probe address. It does not say this supervisor owns
// that process.
func (s *Supervisor) RegistryListening() bool {
	if s == nil {
		return false
	}
	return registryAnswers(s.probeHost, s.probePort) == nil
}

// processRunning reports whether the tunnel process this supervisor
// tracks is still alive. It does not probe the registry.
func (s *Supervisor) processRunning() bool {
	s.mu.Lock()
	running := s.cmd != nil && s.cmd.Process != nil
	adopted := s.adoptedPID
	s.mu.Unlock()
	if adopted > 0 {
		running = pidAlive(adopted)
	}
	return running
}

// Alive implements health.ManagedProcess: process running AND registry responsive.
func (s *Supervisor) Alive() bool {
	if !s.processRunning() {
		return false
	}
	if err := registryAnswers(s.probeHost, s.probePort); err != nil {
		return false
	}
	s.mu.Lock()
	s.registrySeen = true
	s.mu.Unlock()
	return true
}

// registryUp is Start's first probe. A process that is not running is
// (false, nil), and Start may launch one. A running process whose
// registry does not answer within the caller's deadline and the startup
// budget is an error: Start must not replace that tunnel on a guess.
func (s *Supervisor) registryUp(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !s.processRunning() {
		return false, nil
	}
	remaining := registryStartupBudget
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d < remaining {
			remaining = d
		}
	}
	if remaining <= 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, errors.New("iostunnel registry did not answer before the startup budget")
	}
	err, answered := s.probeRegistry(ctx, remaining)
	if !answered {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, errors.New("iostunnel registry did not answer before the startup budget")
	}
	if err != nil {
		return false, nil
	}
	s.mu.Lock()
	s.registrySeen = true
	s.mu.Unlock()
	return true, nil
}

// ownChildAlive reports whether the tunnel process this supervisor
// spawned is still running. An adopted tunnel is not our child: it was
// adopted only because the registry was already listening.
func (s *Supervisor) ownChildAlive() bool {
	s.mu.Lock()
	cmd := s.cmd
	s.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return false
	}
	return pidAlive(cmd.Process.Pid)
}

func (s *Supervisor) seenRegistry() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registrySeen
}

// waitForRegistry polls until our child publishes the registry, the
// child exits, the context ends, or the startup budget runs out.
// It does not hold s.mu across the wait.
func (s *Supervisor) waitForRegistry(ctx context.Context) error {
	deadline := time.Now().Add(registryStartupBudget)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errors.New("iostunnel registry did not answer before the startup budget")
		}
		err, answered := s.probeRegistry(ctx, remaining)
		if !answered {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("iostunnel registry did not answer before the startup budget")
		}
		if err == nil {
			s.mu.Lock()
			s.registrySeen = true
			s.mu.Unlock()
			return nil
		}
		if !s.ownChildAlive() {
			return errors.New("iostunnel child exited before the registry answered")
		}
		if !time.Now().Before(deadline) {
			return errors.New("iostunnel registry did not answer before the startup budget")
		}
		wait := registryStartupPoll
		if until := time.Until(deadline); until < wait {
			wait = until
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// probeRegistry bounds one registryAnswers call by remaining and by ctx.
// answered is false when the bound won; the probe goroutine is left to
// finish so a slow list cannot stretch the startup budget.
func (s *Supervisor) probeRegistry(ctx context.Context, remaining time.Duration) (error, bool) {
	errc := make(chan error, 1)
	go func() {
		errc <- registryAnswers(s.probeHost, s.probePort)
	}()
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case err := <-errc:
		return err, true
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return ctx.Err(), false
	}
}

// Start launches `ios tunnel start --userspace` and returns once the
// subprocess is running. The subprocess inherits the parent's stderr
// (which is what go-ios uses for its structured JSON log lines), so
// tunnel logs interleave with spyder's slog output.
//
// A healthy tunnel is left in place. Our own child that has not yet
// published the registry is waited on, not killed and replaced
// (🎯T337). A child that already answered, or an adopted tunnel whose
// registry has gone, is stopped and started again (🎯T90.5.1).
func (s *Supervisor) Start(ctx context.Context) error {
	// A healthy tunnel, ours or adopted, is already what Start asks for;
	// replacing it would drop every resident runner riding on it.
	// This probe is bounded by the same budget as waitForRegistry. Alive
	// is not: the health loop calls it on its own cadence.
	up, err := s.registryUp(ctx)
	if err != nil {
		return err
	}
	if up {
		return nil
	}
	if s.ownChildAlive() && !s.seenRegistry() {
		err := s.waitForRegistry(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("iostunnel: replacing a child whose registry did not answer", "error", err)
	}
	s.mu.Lock()
	have := s.cmd != nil || s.adoptedPID != 0
	s.mu.Unlock()
	if have {
		_ = s.Stop(ctx)
	}
	// Spawning while something else serves the port only makes a tunnel
	// that dies on bind, which Start would report as success (🎯T334).
	if adopted, err := s.claimPort(ctx); err != nil || adopted {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil || s.adoptedPID != 0 {
		// Another Start won the race.
		return nil
	}
	return s.startLocked(ctx)
}

func (s *Supervisor) startLocked(ctx context.Context) error {
	// Use plain exec.Command (not exec.CommandContext) so ctx
	// cancellation alone doesn't kill the child — Stop owns the
	// teardown sequence and needs to send SIGTERM first for clean
	// shutdown of the user-space TUN.
	cmd := exec.Command(s.binPath, "tunnel", "start", "--userspace")

	// go-ios writes selfIdentity.plist (and the per-device pair
	// records) to its cwd. Under launchctl / brew services the cwd
	// is "/" which is read-only, so the tunnel exits immediately
	// with "open selfIdentity.plist: read-only file system". Pin the
	// cwd to ~/.spyder/iostunnel so the pair records have a stable,
	// writable home that survives across spyder restarts.
	tunnelCwd := filepath.Join(paths.Base(), "iostunnel")
	if err := os.MkdirAll(tunnelCwd, 0o755); err != nil {
		return fmt.Errorf("iostunnel: create cwd %s: %w", tunnelCwd, err)
	}
	cmd.Dir = tunnelCwd

	// Detach from spyder's controlling terminal. Without Setpgid the
	// tunnel inherits spyder's pgid and would receive Ctrl-C / SIGINT
	// directly — racing Stop's structured shutdown.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("iostunnel: start %s: %w", s.binPath, err)
	}
	s.cmd = cmd
	s.registrySeen = false
	s.writeRecord(cmd.Process.Pid, s.binPath)
	slog.Info("iostunnel: started", "binary", s.binPath, "pid", cmd.Process.Pid)

	// Reap the process when it exits so we don't leak zombies.
	// Restart is owned by health.Supervisor.Supervise (🎯T90.5.1): when
	// Alive() goes false, Supervise calls Start again. Do not restart here.
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		// Only clear if this Wait matches the current cmd (not a newer Start).
		if s.cmd == cmd {
			s.cmd = nil
		}
		released := s.released
		s.mu.Unlock()
		if !released {
			s.clearRecord(cmd.Process.Pid)
		}
		if err != nil {
			slog.Error("iostunnel: subprocess exited", "error", err)
		} else {
			slog.Info("iostunnel: subprocess exited")
		}
	}()

	return nil
}

// Stop signals the tunnel subprocess to exit (SIGTERM, then SIGKILL
// after a grace period) and waits for it to reap. Safe to call even
// if Start was never called or has already returned.
func (s *Supervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	if s.released {
		s.mu.Unlock()
		return nil
	}
	cmd := s.cmd
	s.cmd = nil
	adopted := s.adoptedPID
	s.adoptedPID = 0
	s.mu.Unlock()
	if adopted > 0 {
		s.clearRecord(adopted)
		return stopAdopted(ctx, adopted)
	}
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	s.clearRecord(cmd.Process.Pid)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		// Already exited, or no permission. Best-effort.
		slog.Error("iostunnel: SIGTERM failed; falling through", "error", err)
	}

	// Wait up to 3 s for clean shutdown, then SIGKILL. The Wait()
	// call in the Start goroutine may already have run; we need our
	// own bounded wait independent of it.
	done := make(chan error, 1)
	go func() {
		_, err := cmd.Process.Wait()
		done <- err
	}()

	deadline := time.NewTimer(stopGrace)
	defer deadline.Stop()
	select {
	case err := <-done:
		if err != nil && !isAlreadyReaped(err) {
			slog.Info("iostunnel: process Wait returned error (likely already reaped)", "error", err)
		}
		slog.Info("iostunnel: stopped cleanly")
		return nil
	case <-deadline.C:
		_ = cmd.Process.Kill()
		<-done
		slog.Warn("iostunnel: SIGTERM timed out; SIGKILLed")
		return nil
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done
		return ctx.Err()
	}
}

// stopAdopted ends an adopted tunnel, which is not our child: SIGTERM,
// then SIGKILL if it is still up after the grace period.
func stopAdopted(ctx context.Context, pid int) error {
	_ = signalPID(pid, syscall.SIGTERM)
	deadline := time.Now().Add(stopGrace)
	for time.Now().Before(deadline) && pidAlive(pid) {
		select {
		case <-ctx.Done():
			_ = signalPID(pid, syscall.SIGKILL)
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if pidAlive(pid) {
		_ = signalPID(pid, syscall.SIGKILL)
		// Wait for it to go, so a tunnel started next can bind the port.
		killDeadline := time.Now().Add(stopGrace)
		for time.Now().Before(killDeadline) && pidAlive(pid) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		if pidAlive(pid) {
			return fmt.Errorf("iostunnel: tunnel pid %d survived SIGKILL", pid)
		}
		slog.Warn("iostunnel: adopted tunnel ignored SIGTERM; SIGKILLed", "pid", pid)
		return nil
	}
	slog.Info("iostunnel: stopped adopted tunnel", "pid", pid)
	return nil
}

// stopGrace is how long Stop waits after SIGTERM before SIGKILL.
var stopGrace = 3 * time.Second

// isAlreadyReaped is true when Process.Wait fails because the
// goroutine in Start already reaped the process. ECHILD is what the
// kernel returns in that case on macOS / Linux.
func isAlreadyReaped(err error) bool {
	var pathErr *os.SyscallError
	if errors.As(err, &pathErr) && errors.Is(pathErr.Err, syscall.ECHILD) {
		return true
	}
	// Some platforms return a wrapped error string; do a substring
	// match as a defensive fallback.
	return err == io.EOF
}
