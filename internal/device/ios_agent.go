// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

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
	"strings"
	"sync"
	"syscall"
	"time"

	goios_ios "github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/house_arrest"
	"github.com/danielpaulus/go-ios/ios/testmanagerd"

	"github.com/marcelocantos/spyder/internal/agent"
)

// agentHoldSettle is how long a new runner must stay alive before
// supervision treats the launch as a resident process.
const agentHoldSettle = 2 * time.Second

// agentLaunchBudget bounds one resident-runner start, including Apple's
// consent prompt failing the testmanagerd handshake.
const agentLaunchBudget = 45 * time.Second

// agentProbeBudget bounds one process or install lookup. A stuck DTX
// read must not pin supervision; cancellation closes that connection.
const agentProbeBudget = 15 * time.Second

// TestBouncingBallBundleID is the fixture app at ios/BouncingBall.
// Live journeys may launch it. Production idle stops the bundle
// launch_app recorded, not this constant.
const TestBouncingBallBundleID = "com.marcelocantos.spyder.BouncingBall"

// lockProbeBudget bounds one springboard getLockState read. The
// connection stays open until the reply or this deadline. Closing
// earlier turns a live read into EOF and looks like an unlock.
const lockProbeBudget = 5 * time.Second

// AutomationHost is the iOS side of agent.Supervisor: tether, lock,
// runner process, and the resident XCTest session. It does not decide
// transitions; the supervisor does.
type AutomationHost struct {
	IOS *IOSAdapter
	// AUT is an explicit override. Production leaves it empty;
	// NoteLaunched records the bundle launch_app actually started.
	AUT string
	// DeviceKit, when set, makes the resident runner on the devices it
	// selects the DeviceKit game-input agent instead of AlertRunner
	// (🎯T175). Other devices keep AlertRunner.
	DeviceKit *DeviceKitAgent

	mu             sync.Mutex
	holds          map[string]*runnerHold
	consent        map[string]string
	leases         map[string]bool
	clientSessions map[string]int
	launched       map[string]string
	installs       int
	launches       int
	hostDrops      int
	leaseDrops     int
	lockDetail     map[string]string
	lockSeen       map[string]lockObservation // last known lock read (🎯T194.1)
	probeNote      map[string]string
	installGen     map[string]string

	// lockRead, lockExec, and bootSource feed Probe in hermetic tests.
	// Production leaves them nil. iOS 17+ lock state comes from
	// devicectl; older devices use springboard getLockState. The boot
	// id is the device's RSD BootSessionUUID.
	lockRead   func(id string) (map[string]any, error)
	lockExec   func(ctx context.Context, udid string) ([]byte, error)
	bootSource func(id string) string
	// holdRun and readyProbe replace the resident session and the
	// DeviceKit JSON-RPC readiness check in hermetic tests.
	holdRun    func(ctx context.Context, id string, out io.Writer) error
	readyProbe func(id string, pid int) bool
	// readyFault, when it returns an error, is a failed probe rather
	// than a runner that answered not-ready. Tests use it to force
	// readyUnknown without a DeviceKit session.
	readyFault func(id string, pid int) error
	// launchBudget and pendingPoll shorten the launch probe and the
	// consent-pending poll in hermetic tests. Zero means production.
	launchBudget time.Duration
	pendingPoll  time.Duration
	// hostScan, hostSignal, and hostAlive replace the Mac process table
	// (ps, kill) for runwda host ownership in hermetic tests.
	hostScan   func(udid string) []runwdaProc
	hostSignal func(pid int, sig syscall.Signal) error
	hostAlive  func(pid int) bool

	lastExit map[string]string
}

// runnerHold is one resident launch this process started. Ownership is
// the launch, not the device pid: while the session (for DeviceKit, the
// spawned `ios runwda` host process) is alive, whatever runner pid the
// device reports for the agent bundle is this launch's (🎯T175). The
// fields below cancel/done are guarded by AutomationHost.mu.
type runnerHold struct {
	cancel context.CancelFunc
	done   chan struct{}
	// pid is the latest device runner pid seen for this launch.
	pid int
	// hostPID is the spawned host process (runwda); 0 for in-process
	// AlertRunner sessions and hermetic holds.
	hostPID int
	// launching: inside startHold's readiness budget. pending: past the
	// budget, alive, waiting on the owner's approval. Neither is ready
	// and neither may be replaced by another launch.
	launching bool
	pending   bool
	expired   bool
	// adopted: a previous daemon's host this daemon took over (🎯T233).
	adopted bool
	since   time.Time
	msg     string
}

// NewAutomationHost binds an iOS adapter to the XCTest agent bundles.
func NewAutomationHost(ios *IOSAdapter) *AutomationHost {
	h := &AutomationHost{
		IOS:            ios,
		holds:          map[string]*runnerHold{},
		consent:        map[string]string{},
		leases:         map[string]bool{},
		clientSessions: map[string]int{},
		lockDetail:     map[string]string{},
		probeNote:      map[string]string{},
		installGen:     map[string]string{},
		lastExit:       map[string]string{},
	}
	if ios != nil {
		ios.automation = h
	}
	return h
}

// Effects are the side effects the supervisor is allowed to perform.
func (h *AutomationHost) Effects() agent.Effects {
	return agent.Effects{
		Launch:          h.Launch,
		Install:         h.Install,
		StopAUT:         h.StopAUT,
		DropHostSession: h.DropHostSession,
		DropLease:       h.DropLease,
		ResetConsent:    h.ResetConsent,
	}
}

// ResetConsent forgets a recorded consent failure. The supervisor calls
// it on a reboot, a confirmed USB reconnect, and an attended retry.
func (h *AutomationHost) ResetConsent(id string) {
	h.mu.Lock()
	delete(h.consent, id)
	h.mu.Unlock()
}

// RestoreConsent records an ended approval from the previous process
// so the first probe after a restart does not launch a new prompt.
func (h *AutomationHost) RestoreConsent(id, msg string) {
	if h == nil || id == "" || msg == "" {
		return
	}
	h.mu.Lock()
	if h.consent == nil {
		h.consent = map[string]string{}
	}
	h.consent[id] = msg
	h.mu.Unlock()
}

// ConsentMessage is the recorded ended-consent text, or empty.
func (h *AutomationHost) ConsentMessage(id string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.consent[id]
}

// liveHold is the hold for id whose session has not ended. Callers
// hold h.mu.
func (h *AutomationHost) liveHold(id string) *runnerHold {
	hold := h.holds[id]
	if hold == nil {
		return nil
	}
	select {
	case <-hold.done:
		return nil
	default:
		return hold
	}
}

// InstallCount is how many times a bundle was actually copied to a device.
func (h *AutomationHost) InstallCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.installs
}

// LaunchCount is how many resident XCTest sessions were started.
func (h *AutomationHost) LaunchCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.launches
}

// HostDrops is how many times idle dropped a client build/test session.
func (h *AutomationHost) HostDrops() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hostDrops
}

// LeaseDrops is how many times idle dropped the build lease flag.
func (h *AutomationHost) LeaseDrops() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.leaseDrops
}

// lockObservation is one known lock read.
type lockObservation struct {
	locked bool
	at     time.Time
}

// lockFresh is how long a lock read stands in for the device's state.
// The supervisor probes every agent tick (30 s).
const lockFresh = 2 * time.Minute

// LastLock returns the supervisor's last known lock read for id, if it
// is recent enough to report (🎯T194.1).
func (h *AutomationHost) LastLock(id string) (locked, ok bool) {
	if h == nil {
		return false, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	o, found := h.lockSeen[id]
	if !found || time.Since(o.at) > lockFresh {
		return false, false
	}
	return o.locked, true
}

// LockDetail is the last lock probe for a device (raw state or error).
func (h *AutomationHost) LockDetail(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lockDetail[id]
}

// ProbeNote is the last runner-process lookup for a device.
func (h *AutomationHost) ProbeNote(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.probeNote[id]
}

// ClientSessions is the number of host xcodebuild/testmanagerd sessions
// held for a client build. The resident agent channel is not one of them.
func (h *AutomationHost) ClientSessions(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clientSessions[id]
}

// ChannelOpen reports whether this process is holding the resident
// XCTest session that keeps the runner alive.
func (h *AutomationHost) ChannelOpen(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.liveHold(id) != nil
}

// NoteClientSession records a host build/test session the supervisor
// must drop on idle. The resident runner channel is not recorded here.
func (h *AutomationHost) NoteClientSession(id string) {
	h.mu.Lock()
	h.clientSessions[id]++
	h.mu.Unlock()
}

// NoteLaunched records the bundle a successful launch_app started.
// Idle terminates that bundle. The fixture app is not a default.
func (h *AutomationHost) NoteLaunched(id, bundle string) {
	if h == nil || id == "" || bundle == "" {
		return
	}
	if isAgentBundle(bundle) {
		return
	}
	h.mu.Lock()
	if h.launched == nil {
		h.launched = map[string]string{}
	}
	h.launched[id] = bundle
	h.mu.Unlock()
}

// LaunchedBundle is the bundle NoteLaunched recorded for id.
func (h *AutomationHost) LaunchedBundle(id string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.launched[id]
}

func (h *AutomationHost) autBundle(id string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	noted := h.launched[id]
	h.mu.Unlock()
	if noted != "" {
		return noted
	}
	return h.AUT
}

// NoteLease records that a build/Unity lease is held. Spyder has no
// Unity lease object; callers set this only when they actually hold one.
func (h *AutomationHost) NoteLease(id string, held bool) {
	h.mu.Lock()
	h.leases[id] = held
	h.mu.Unlock()
}

// Probe reads tether, lock, runner, and the app under test.
func (h *AutomationHost) Probe(id string) (agent.Observation, error) {
	if h.IOS == nil {
		return agent.Observation{}, errors.New("ios adapter is nil")
	}
	if err := h.DeviceKit.Err(); err != nil {
		// A bad backend setting must not quietly fall back to AlertRunner.
		return agent.Observation{}, fmt.Errorf("resident agent backend: %w", err)
	}
	tethered := h.tethered(id)
	locked, lockKnown, detail := h.locked(id)
	h.mu.Lock()
	h.lockDetail[id] = detail
	if lockKnown {
		if h.lockSeen == nil {
			h.lockSeen = map[string]lockObservation{}
		}
		h.lockSeen[id] = lockObservation{locked: locked, at: time.Now()}
	}
	consent := h.consent[id]
	hostSession := h.clientSessions[id] > 0
	lease := h.leases[id]
	h.mu.Unlock()

	installed, gen, instErr := h.installed(id)
	pid, alive, detail, runErr := h.observeRunner(id)
	h.mu.Lock()
	h.probeNote[id] = detail
	h.mu.Unlock()
	if strings.Contains(detail, "reusing open hold") {
		slog.Warn("runner process probe failed", "device", id, "detail", detail)
	}
	if runErr != nil {
		return agent.Observation{}, runErr
	}
	if instErr != nil {
		return agent.Observation{}, instErr
	}
	authorized := alive && consent == ""
	pending, pendingMsg, hostPID := false, "", 0
	var probeFailed, verified bool
	var verifiedDetail string
	if h.usesDeviceKit(id) {
		st, err := h.probeDeviceKit(id, pid, alive)
		if err != nil {
			return agent.Observation{}, err
		}
		pending, pendingMsg, hostPID = st.pending, st.msg, st.hostPID
		probeFailed, verified, verifiedDetail = st.probeFailed, st.verified, st.verifiedDetail
		if st.approved || st.verified {
			h.mu.Lock()
			delete(h.consent, id)
			h.mu.Unlock()
			consent = ""
		}
		if st.expired {
			h.mu.Lock()
			consent = h.consent[id]
			h.mu.Unlock()
		}
		if st.probeFailed {
			authorized = false
		} else {
			authorized = st.authorized && consent == "" && !pending
		}
	}
	h.mu.Lock()
	lastExit := h.lastExit[id]
	h.mu.Unlock()
	consentMsg := consent
	if pending {
		consentMsg = pendingMsg
	}
	aut := h.autBundle(id)
	autRunning := false
	if aut != "" {
		if p, err := h.appPID(id, aut); err == nil && p > 0 {
			autRunning = true
		}
	}
	return agent.Observation{
		Tethered:          tethered,
		Locked:            locked,
		LockKnown:         lockKnown,
		BootID:            h.bootID(id),
		RunnerPID:         pid,
		RunnerAlive:       alive,
		Authorized:        authorized,
		ConsentRequired:   consent != "" && !pending,
		ConsentActionable: pending,
		ConsentMessage:    consentMsg,
		ConsentPending:    pending,
		HostPID:           hostPID,
		LastExit:          lastExit,
		Installed:         installed,
		InstallGen:        gen,
		AUTBundle:         aut,
		AUTRunning:        autRunning,
		HostSession:       hostSession,
		LeaseHeld:         lease,
		ProbeFailed:       probeFailed,
		Verified:          verified,
		VerifiedDetail:    verifiedDetail,
	}, nil
}

func (h *AutomationHost) processSeam() bool {
	return h != nil && h.IOS != nil && h.IOS.pidProbe != nil
}

func (h *AutomationHost) tethered(id string) bool {
	// Hermetic AppPID tests have no usbmux. Production adapters leave pidProbe nil.
	if h.processSeam() {
		return true
	}
	list, err := h.IOS.List()
	if err != nil {
		return false
	}
	for _, info := range list {
		if info.UUID == id {
			return true
		}
	}
	return false
}

func (h *AutomationHost) locked(id string) (locked, known bool, detail string) {
	if h.lockRead != nil {
		resp, err := h.lockRead(id)
		return interpretLock(resp, err)
	}
	// Hermetic process probes have no device. A test that supplies
	// lockExec is driving the devicectl parser, so it must not take
	// this shortcut.
	if h.processSeam() && h.lockExec == nil {
		return false, true, "process probe seam"
	}
	locked, known, detail = h.lockViaDevicectl(id)
	if known || h.lockExec != nil {
		return locked, known, detail
	}
	if h.supportsRSD(id) {
		// iOS 17+ springboard getLockState connects and the device
		// closes the socket. That EOF is not an unlock.
		return false, false, detail
	}
	sbLocked, sbKnown, sbDetail := h.lockViaSpringboard(id)
	if sbKnown {
		return sbLocked, sbKnown, sbDetail
	}
	if detail == "" {
		return false, false, sbDetail
	}
	return false, false, detail + "; " + sbDetail
}

// lockViaDevicectl runs `xcrun devicectl device info lockState`. A
// command or parse failure is not a known unlock.
func (h *AutomationHost) lockViaDevicectl(id string) (bool, bool, string) {
	ctx, cancel := context.WithTimeout(context.Background(), agentProbeBudget)
	defer cancel()
	var raw []byte
	var err error
	if h.lockExec != nil {
		raw, err = h.lockExec(ctx, id)
	} else {
		raw, err = devicectlLockState(ctx, id)
	}
	if err != nil {
		return false, false, err.Error()
	}
	return interpretDevicectlLock(raw)
}

func devicectlLockState(ctx context.Context, udid string) ([]byte, error) {
	if strings.TrimSpace(udid) == "" {
		return nil, errors.New("devicectl lockState requires a udid")
	}
	timeout := int(agentProbeBudget / time.Second)
	noteContact(ctx, udid, "devicectl", "lockState")
	cmd := exec.CommandContext(ctx, "xcrun", "devicectl", "device", "info", "lockState",
		"--device", udid,
		"--timeout", fmt.Sprintf("%d", timeout),
		"--json-output", "-",
		"--quiet")
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("devicectl lockState: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("devicectl lockState: %w", err)
	}
	return out, nil
}

// interpretDevicectlLock reads the lockState JSON document.
// passcodeRequired means the screen is locked. unlockedSinceBoot false
// means the device has not been unlocked since boot, which is also locked.
// A missing or failed document is not known.
func interpretDevicectlLock(raw []byte) (locked, known bool, detail string) {
	var doc struct {
		Info struct {
			Outcome string `json:"outcome"`
		} `json:"info"`
		Result struct {
			PasscodeRequired  *bool `json:"passcodeRequired"`
			UnlockedSinceBoot *bool `json:"unlockedSinceBoot"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, false, "devicectl lockState unreadable: " + err.Error()
	}
	if doc.Info.Outcome != "success" {
		if doc.Info.Outcome == "" {
			return false, false, "devicectl lockState missing outcome"
		}
		return false, false, "devicectl lockState outcome=" + doc.Info.Outcome
	}
	if doc.Result.PasscodeRequired == nil {
		return false, false, "devicectl lockState missing passcodeRequired"
	}
	if *doc.Result.PasscodeRequired {
		return true, true, "devicectl passcodeRequired=true"
	}
	if doc.Result.UnlockedSinceBoot != nil && !*doc.Result.UnlockedSinceBoot {
		return true, true, "devicectl unlockedSinceBoot=false"
	}
	return false, true, "devicectl passcodeRequired=false"
}

func (h *AutomationHost) supportsRSD(id string) bool {
	if h == nil || h.IOS == nil || h.IOS.goios == nil || id == "" {
		return false
	}
	dev, err := h.IOS.goios.Session(id)
	if err != nil {
		return false
	}
	return dev.SupportsRsd()
}

func (h *AutomationHost) lockViaSpringboard(id string) (bool, bool, string) {
	if h.IOS == nil || h.IOS.goios == nil {
		return false, false, "ios session is not configured"
	}
	dev, err := h.IOS.goios.Session(id)
	if err != nil {
		return false, false, err.Error()
	}
	type result struct {
		locked bool
		known  bool
		detail string
	}
	ch := make(chan result, 1)
	box := &lockConn{}
	go func() {
		c, err := connectSpringboard(dev)
		if err != nil {
			ch <- result{detail: err.Error()}
			return
		}
		if !box.store(c) {
			return
		}
		defer box.close()
		codec := goios_ios.NewPlistCodecReadWriter(c.Reader(), c.Writer())
		if err := codec.Write(map[string]any{"command": "getLockState"}); err != nil {
			ch <- result{detail: err.Error()}
			return
		}
		var resp map[string]any
		if err := codec.Read(&resp); err != nil {
			ch <- result{detail: err.Error()}
			return
		}
		locked, known, detail := interpretLock(resp, nil)
		ch <- result{locked: locked, known: known, detail: detail}
	}()
	timer := time.NewTimer(lockProbeBudget)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.locked, r.known, r.detail
	case <-timer.C:
		box.close()
		return false, false, "lock probe timed out"
	}
}

// lockConn closes a springboard connection exactly once. store after
// close closes the new connection immediately so a late dial cannot
// outlive the probe budget.
type lockConn struct {
	mu     sync.Mutex
	c      goios_ios.DeviceConnectionInterface
	closed bool
}

func (b *lockConn) store(c goios_ios.DeviceConnectionInterface) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		c.Close()
		return false
	}
	b.c = c
	return true
}

func (b *lockConn) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.c != nil {
		b.c.Close()
		b.c = nil
	}
}

// connectSpringboard opens getLockState on the lockdown service. iOS 17+
// does not use this path: the device closes that socket, and the RSD
// shim resets during checkin. Those devices use devicectl lockState.
func connectSpringboard(dev goios_ios.DeviceEntry) (goios_ios.DeviceConnectionInterface, error) {
	return goios_ios.ConnectToService(dev, "com.apple.springboardservices")
}

// interpretLock turns one getLockState result into the supervision bit.
// A read error or an unreadable state is not locked and not known, so
// the supervisor must not report ready. state != 0 is locked.
func interpretLock(resp map[string]any, err error) (locked, known bool, detail string) {
	if err != nil {
		return false, false, err.Error()
	}
	if resp == nil {
		return false, false, "lock probe returned no state"
	}
	state, ok := lockStateValue(resp["state"])
	if !ok {
		return false, false, fmt.Sprintf("lock probe state unreadable: %#v", resp["state"])
	}
	return state != 0, true, fmt.Sprintf("springboard state=%d", state)
}

func lockStateValue(v any) (uint64, bool) {
	switch n := v.(type) {
	case uint64:
		return n, true
	case uint32:
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case float64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	default:
		return 0, false
	}
}

func (h *AutomationHost) bootID(id string) string {
	if h.bootSource != nil {
		return h.bootSource(id)
	}
	if h.IOS == nil || h.IOS.goios == nil || id == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), agentProbeBudget)
	defer cancel()
	got, err := h.IOS.goios.BootSessionUUID(ctx, id)
	if err != nil || got == "" {
		slog.Warn("boot session id unavailable", "device", id, "error", err)
		return ""
	}
	return got
}

func (h *AutomationHost) appPID(id, bundle string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), agentProbeBudget)
	defer cancel()
	return h.IOS.AppPIDContext(ctx, id, bundle)
}

func (h *AutomationHost) installed(id string) (bool, string, error) {
	if h.processSeam() {
		return true, "1.0+1.0", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), agentProbeBudget)
	defer cancel()
	apps, err := h.IOS.ListAppsContext(ctx, id)
	if err != nil {
		if gen, ok := h.cachedGen(id); ok {
			return true, gen, nil
		}
		return false, "", err
	}
	var hostVer, runnerVer string
	hostOK, runnerOK := false, false
	for _, app := range apps {
		switch app.BundleID {
		case alertHostBundle:
			hostOK = true
			hostVer = app.Version
		case alertRunnerBundle:
			runnerOK = true
			runnerVer = app.Version
		}
	}
	if !hostOK || !runnerOK {
		return false, "", nil
	}
	if runnerVer == "" {
		runnerVer = "unknown"
	}
	gen := hostVer + "+" + runnerVer
	h.rememberGen(id, gen)
	return true, gen, nil
}

func (h *AutomationHost) rememberGen(id, gen string) {
	h.mu.Lock()
	h.installGen[id] = gen
	h.mu.Unlock()
}

func (h *AutomationHost) cachedGen(id string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	gen := h.installGen[id]
	return gen, gen != ""
}

func appAbsent(err error) bool {
	return err != nil && strings.Contains(err.Error(), "app not running")
}

func (h *AutomationHost) heldPID(id string) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hold := h.liveHold(id)
	if hold == nil || hold.pid <= 0 || hold.launching || hold.pending {
		return 0, false
	}
	return hold.pid, true
}

// observeRunner reads the supervised xctrunner. A stuck process list is
// not a dead runner: one retry, then the pid of a hold this process
// still owns. Only "app not running" means the runner is gone.
func (h *AutomationHost) observeRunner(id string) (int, bool, string, error) {
	bundle := h.RunnerBundleFor(id)
	pid, err := h.appPID(id, bundle)
	if err == nil && pid > 0 {
		return pid, true, fmt.Sprintf("runner pid %d", pid), nil
	}
	if appAbsent(err) {
		return 0, false, err.Error(), nil
	}
	first := err
	if err != nil {
		pid, err = h.appPID(id, bundle)
		if err == nil && pid > 0 {
			return pid, true, fmt.Sprintf("runner pid %d after retry (%v)", pid, first), nil
		}
		if appAbsent(err) {
			return 0, false, err.Error(), nil
		}
	}
	if hold, ok := h.heldPID(id); ok {
		return hold, true, fmt.Sprintf("process list failed (%v); reusing open hold pid %d", err, hold), nil
	}
	if err == nil {
		return 0, false, "runner pid 0", nil
	}
	return 0, false, err.Error(), err
}

// Launch replaces an unhealthy runner with one resident XCTest session.
// The supervisor calls it only for a dead or unauthorized runner.
func (h *AutomationHost) Launch(id string) (int, error) {
	if h.usesDeviceKit(id) {
		return h.launchDeviceKit(id)
	}
	if pid, alive, _, err := h.observeRunner(id); err == nil && alive && pid > 0 {
		return pid, nil
	}
	h.stopHold(id)
	ctx, cancel := context.WithTimeout(manualRequest(), agentProbeBudget)
	_ = h.IOS.TerminateAppContext(ctx, id, alertRunnerBundle)
	cancel()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pid, err := h.appPID(id, alertRunnerBundle)
		if err != nil || pid <= 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	pid, err := h.startHold(id)
	if err != nil {
		return 0, err
	}
	h.mu.Lock()
	h.probeNote[id] = fmt.Sprintf("launched runner pid %d", pid)
	h.mu.Unlock()
	return pid, nil
}

func (h *AutomationHost) startHold(id string) (int, error) {
	bundle := h.RunnerBundleFor(id)
	deviceKit := bundle == DeviceKitRunnerBundle
	out := &tailBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	hold := &runnerHold{cancel: cancel, done: make(chan struct{}), launching: true, since: time.Now()}
	h.mu.Lock()
	if live := h.liveHold(id); live != nil && (live.launching || live.pending) {
		msg := live.msg
		h.mu.Unlock()
		cancel()
		if msg == "" {
			msg = fmt.Sprintf("a launch on %s is already in progress", id)
		}
		return 0, fmt.Errorf("%w: %s", agent.ErrConsentPending, msg)
	}
	// Registered before the session starts so a concurrent tick sees
	// this launch as ours, never as a stale or foreign runner.
	h.holds[id] = hold
	h.mu.Unlock()
	gate := h.holdInitializer(id, deviceKit)
	errCh := make(chan error, 1)
	go func() {
		defer close(hold.done)
		err := h.runSession(ctx, id, out, func(pid int) {
			h.mu.Lock()
			hold.hostPID = pid
			h.mu.Unlock()
			slog.Info("resident agent launch started", "device", id, "bundle", bundle, "host_pid", pid)
		})
		h.noteExit(id, hold, ctx, err, out)
		errCh <- err
	}()
	budget := h.launchBudget
	if budget <= 0 {
		budget = agentLaunchBudget
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	var stableSince time.Time
	sawPID := 0
	for {
		select {
		case err := <-errCh:
			gate.release()
			cancel()
			<-hold.done
			if err == nil {
				err = errors.New("resident XCTest ended")
			}
			if consentish(err) || consentish(errors.New(out.string())) {
				h.mu.Lock()
				h.consent[id] = err.Error()
				h.mu.Unlock()
				return 0, fmt.Errorf("%w: %s", agent.ErrConsent, err.Error())
			}
			return 0, err
		case <-timer.C:
			gate.release()
			if deviceKit {
				// The launch is alive but the runner has not answered: iOS
				// is most likely showing Enable UI Automation. Keep this
				// launch, owned and tracked, for the consent window. It is
				// not relaunched or counted again while it waits; a watcher
				// keeps polling readiness on this same launch.
				window := h.DeviceKit.consentWindow()
				h.mu.Lock()
				hostPID := hold.hostPID
				msg := fmt.Sprintf("DeviceKit launch (host pid %d) is alive but the runner has not answered on :%d after %s; approve Enable UI Automation (Touch ID or passcode) on the device. Waiting up to %s from launch.", hostPID, deviceKitPort, budget, window)
				hold.launching = false
				hold.pending = true
				hold.pid = sawPID
				hold.msg = msg
				delete(h.consent, id)
				h.probeNote[id] = msg
				h.mu.Unlock()
				slog.Warn("resident agent launch waiting for consent", "device", id, "host_pid", hostPID, "runner_pid", sawPID, "window", window, "output", lastLine(out.string()))
				go h.watchPending(id, hold)
				return 0, fmt.Errorf("%w: %s", agent.ErrConsentPending, msg)
			}
			cancel()
			<-hold.done
			return 0, fmt.Errorf("resident XCTest runner did not stay up on %s", id)
		case <-time.After(200 * time.Millisecond):
			if !gate.done() {
				continue
			}
			pid, err := h.appPID(id, bundle)
			if err != nil || pid <= 0 {
				stableSince = time.Time{}
				continue
			}
			if pid != sawPID {
				sawPID = pid
				stableSince = time.Time{}
			}
			if stableSince.IsZero() {
				stableSince = time.Now()
				continue
			}
			if time.Since(stableSince) < agentHoldSettle {
				continue
			}
			if deviceKit && !h.ready(id, pid) {
				// A live pid also exists while iOS waits for approval.
				continue
			}
			h.mu.Lock()
			hold.launching = false
			hold.pid = pid
			delete(h.consent, id)
			h.launches++
			h.mu.Unlock()
			return pid, nil
		}
	}
}

// noteExit logs every resident launch exit with its status and output
// tail, and keeps the last one for agent_status (🎯T175).
func (h *AutomationHost) noteExit(id string, hold *runnerHold, ctx context.Context, err error, out *tailBuf) {
	text := out.string()
	h.mu.Lock()
	hostPID, runnerPID, pending, expired := hold.hostPID, hold.pid, hold.pending, hold.expired
	h.mu.Unlock()
	reason := "exited with status 0"
	if err != nil {
		reason = err.Error()
	}
	switch {
	case expired:
		reason = "stopped: no approval within the consent window"
	case ctx.Err() != nil:
		reason = "stopped by daemon"
	}
	tail := tailLines(text, 20)
	slog.Warn("resident agent launch exited", "device", id, "host_pid", hostPID, "runner_pid", runnerPID, "pending_consent", pending, "reason", reason, "output_tail", tail)
	summary := fmt.Sprintf("%s host pid %d: %s", time.Now().Format(time.RFC3339), hostPID, reason)
	if last := lastLine(text); last != "" && !strings.Contains(reason, last) {
		summary += "; last output: " + last
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastExit[id] = summary
	if pending && ctx.Err() == nil && (consentish(err) || consentish(errors.New(text))) {
		// The prompt was refused or dismissed: recorded consent, not
		// relaunched until reconnect, attended retry or reboot.
		h.consent[id] = reason
	}
	hold.pending = false
	hold.launching = false
	if h.holds[id] == hold {
		delete(h.holds, id)
	}
}

func tailLines(text string, n int) string {
	text = strings.TrimRight(text, "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 4000 {
		out = out[len(out)-4000:]
	}
	return out
}

// runSession is the resident session: AlertRunner's hold test in
// process, or `ios runwda` for DeviceKit.
func (h *AutomationHost) runSession(ctx context.Context, id string, out io.Writer, started func(int)) error {
	if h.holdRun != nil {
		return h.holdRun(ctx, id, out)
	}
	if h.usesDeviceKit(id) {
		return h.runDeviceKit(ctx, id, out, started)
	}
	return h.runHold(ctx, id)
}

func (h *AutomationHost) runHold(ctx context.Context, id string) error {
	dev, err := h.IOS.goios.Session(id)
	if err != nil {
		return fmt.Errorf("agent session on %s: %w", id, err)
	}
	listener := testmanagerd.NewTestListener(io.Discard, io.Discard, os.TempDir())
	_, err = testmanagerd.RunTestWithConfig(ctx, testmanagerd.TestConfig{
		BundleId:           alertHostBundle,
		TestRunnerBundleId: alertRunnerBundle,
		XctestConfigName:   alertRunnerConfig,
		TestsToRun:         []string{agent.HoldTest},
		TestsToSkip:        nil,
		Device:             dev,
		Listener:           listener,
	})
	if err != nil && consentish(err) {
		return err
	}
	if err != nil {
		return fmt.Errorf("resident XCTest on %s: %w", id, err)
	}
	return nil
}

func (h *AutomationHost) stopHold(id string) {
	h.mu.Lock()
	hold := h.holds[id]
	delete(h.holds, id)
	h.mu.Unlock()
	if hold == nil {
		return
	}
	hold.cancel()
	select {
	case <-hold.done:
	case <-time.After(8 * time.Second):
	}
}

// Install copies the runner only when it is absent. A present bundle
// is left untouched and is not counted as an install. The DeviceKit
// runner is installed by its own project, never by supervision.
func (h *AutomationHost) Install(id string) (string, error) {
	if h.usesDeviceKit(id) {
		return "", fmt.Errorf("DeviceKit runner %s is not installed on %s; install it explicitly (spyder does not install it)", DeviceKitRunnerBundle, id)
	}
	ok, gen, err := h.installed(id)
	if err != nil {
		return "", err
	}
	if ok {
		return gen, nil
	}
	hostApp, runnerApp, err := alertRunnerProducts()
	if err != nil {
		return "", err
	}
	if err := h.IOS.InstallApp(id, hostApp); err != nil {
		return "", err
	}
	if err := h.IOS.InstallApp(id, runnerApp); err != nil {
		return "", err
	}
	h.mu.Lock()
	h.installs++
	h.mu.Unlock()
	_, gen, err = h.installed(id)
	return gen, err
}

// agentStopAttempts is the bounded retry when a process-list read sticks
// during idle. The second call runs only after the first context cancel
// has closed that DTX connection.
const agentStopAttempts = 2

// StopAUT terminates the app under test and leaves the runner alone.
// The bundle launch_app recorded wins over the supervisor's last
// observation so idle stops that app even when the machine has not
// probed since the launch.
func (h *AutomationHost) StopAUT(id, bundle string) error {
	if noted := h.autBundle(id); noted != "" {
		bundle = noted
	}
	if bundle == "" || isAgentBundle(bundle) {
		return nil
	}
	var err error
	for attempt := 0; attempt < agentStopAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(manualRequest(), agentProbeBudget)
		err = h.IOS.TerminateAppContext(ctx, id, bundle)
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}

// DropHostSession closes client build/test sessions. It does not cancel
// the resident XCTest channel: that channel is the runner's process,
// and idle is allowed to keep the runner.
func (h *AutomationHost) DropHostSession(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clientSessions[id] = 0
	h.hostDrops++
	return nil
}

// DropLease clears the build/Unity lease flag Spyder itself recorded.
func (h *AutomationHost) DropLease(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.leases[id] = false
	h.leaseDrops++
	return nil
}

// HealthyPID is the resident runner process, when this host is holding
// it. A one-shot alert tap must not start a second runner in that case.
func (h *AutomationHost) HealthyPID(id string) (int, bool) {
	if _, ok := h.heldPID(id); !ok {
		return 0, false
	}
	pid, alive, _, err := h.observeRunner(id)
	if err != nil || !alive || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// Shutdown ends resident XCTest sessions at process shutdown. Idle
// does not call this. An established DeviceKit runwda is left running
// so the next daemon adopts it with its approval intact (🎯T233);
// everything else (in-process AlertRunner sessions, launches still
// starting or waiting on consent) is stopped. It returns how many
// runners it left; the daemon then leaves the iOS tunnel they ride on
// running as well (🎯T236).
func (h *AutomationHost) Shutdown() (left int) {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	ids := make([]string, 0, len(h.holds))
	for id, hold := range h.holds {
		if hold.hostPID > 0 && h.usesDeviceKit(id) && !hold.launching && !hold.pending {
			slog.Info("leaving resident DeviceKit runner for the next daemon", "device", id, "host_pid", hold.hostPID, "runner_pid", hold.pid)
			left++
			continue
		}
		ids = append(ids, id)
	}
	h.mu.Unlock()
	// In parallel: each stop may wait up to 8s and launchd (ExitTimeOut)
	// gives the whole daemon 10s before SIGKILL orphans runwda children.
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			h.stopHold(id)
		}(id)
	}
	wg.Wait()
	return left
}

// TapButton asks the resident runner to press a SpringBoard button.
func (h *AutomationHost) TapButton(id, button string) error {
	if h.usesDeviceKit(id) {
		return fmt.Errorf("the resident runner on %s is DeviceKit, which has no SpringBoard tap channel; tap through DeviceKit instead", id)
	}
	if h.IOS == nil || h.IOS.goios == nil {
		return errors.New("ios session is not configured")
	}
	dev, err := h.IOS.goios.Session(id)
	if err != nil {
		return err
	}
	afc, err := house_arrest.New(dev, alertRunnerBundle)
	if err != nil {
		return fmt.Errorf("resident agent documents: %w", err)
	}
	defer afc.Close()
	ctx := manualRequest()
	if _, err := afc.Stat("Documents"); err != nil {
		c := command{ctx, id, "agent", "create Documents"}
		p, err := c.authorize()
		if err != nil {
			return err
		}
		if err := c.mkdir(p, afc); err != nil {
			return err
		}
	}
	if err := writeConfigFile(ctx, id, afc, "Documents/spyder-agent-result.txt", []byte("wait\n")); err != nil {
		return err
	}
	if err := writeConfigFile(ctx, id, afc, "Documents/spyder-agent-cmd.txt", []byte(button+"\n")); err != nil {
		return err
	}
	deadline := time.Now().Add(12 * time.Second)
	tmp := filepath.Join(os.TempDir(), "spyder-agent-result-"+id+".txt")
	for time.Now().Before(deadline) {
		if err := afc.PullSingleFile("Documents/spyder-agent-result.txt", tmp); err == nil {
			body, readErr := os.ReadFile(tmp)
			if readErr == nil {
				switch strings.TrimSpace(string(body)) {
				case "tapped":
					return nil
				case "missing":
					return fmt.Errorf("resident agent found no system alert button %q", button)
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("resident agent did not tap %q", button)
}

func consentish(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "enabling automation") ||
		strings.Contains(s, "ui automation") ||
		strings.Contains(s, "passcode") ||
		strings.Contains(s, "touch id")
}

func alertRunnerProducts() (hostApp, runnerApp string, err error) {
	roots := []string{}
	if dir := os.Getenv("SPYDER_ALERT_RUNNER_DIR"); dir != "" {
		roots = append(roots, dir)
	}
	roots = append(roots,
		filepath.Join("ios", "AlertRunner", "build", "Build", "Products", "Debug-iphoneos"),
		filepath.Join("AlertRunner", "build", "Build", "Products", "Debug-iphoneos"),
	)
	for _, root := range roots {
		host := filepath.Join(root, "AlertHost.app")
		runner := filepath.Join(root, "AlertRunner-Runner.app")
		if st, err := os.Stat(host); err == nil && st.IsDir() {
			if st, err := os.Stat(runner); err == nil && st.IsDir() {
				return host, runner, nil
			}
		}
	}
	return "", "", errors.New("alert runner products not found; run make alert-runner")
}
