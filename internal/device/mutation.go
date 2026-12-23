// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/inventory"
)

type interactiveKey struct{}

// WithInteractive marks an explicit user request. Nested dispatch cannot
// turn an unattended request or an existing policy into a manual command.
func WithInteractive(ctx context.Context) context.Context {
	if Unattended(ctx) || InStage(ctx) {
		return ctx
	}
	return context.WithValue(ctx, interactiveKey{}, true)
}
func interactive(ctx context.Context) bool {
	return !Unattended(ctx) && ctx.Value(interactiveKey{}) == true
}

// Explicit entry for legacy manual APIs whose signatures predate contexts.
func manualRequest() context.Context { return WithInteractive(context.Background()) }

type unattendedKey struct{}
type policyKey struct{}
type operationKey struct{}

// A policy is a way to ASK for authority, never authority itself. Its
// lifetime ends with Mutate, even if a preparer retained the context.
type policy struct {
	id, action     string
	guard          func(context.Context) error
	lifetime       context.Context
	mu             sync.Mutex
	refused        error
	closed         bool
	identityFailed atomic.Bool // a best-effort step cannot swallow a lost proof
}

func WithUnattended(ctx context.Context) context.Context {
	return context.WithValue(ctx, unattendedKey{}, true)
}
func Unattended(ctx context.Context) bool {
	v, _ := ctx.Value(unattendedKey{}).(bool)
	return v
}

type wirelessKey struct{}

// AllowWireless lets unattended commands under ctx reach a device over a
// verified Wi-Fi attachment when it has no USB attachment (🎯T322). Each
// such command carries its own on-device identity guard (adbserver.Route).
// Standing orders, pending actions and automatic reservation metadata
// probes opt in. The lab power policy and idle halt stay on USB.
func AllowWireless(ctx context.Context) context.Context {
	return context.WithValue(ctx, wirelessKey{}, true)
}

// WirelessAllowed reports AllowWireless.
func WirelessAllowed(ctx context.Context) bool {
	v, _ := ctx.Value(wirelessKey{}).(bool)
	return v
}

func currentPolicy(ctx context.Context) *policy {
	p, _ := ctx.Value(policyKey{}).(*policy)
	return p
}
func InStage(ctx context.Context) bool { return currentPolicy(ctx) != nil }

// Operation identifies the individual command for which the guard is
// being asked. Bookkeeping for the app itself must not be repeated for
// channel setup, an expansion file, etc.
func Operation(ctx context.Context) string {
	op, _ := ctx.Value(operationKey{}).(string)
	return op
}

var ErrOutsideStage = errors.New("device change refused: missing or mismatched submission policy")

// CheckStage checks entry to preparation. It cannot authorise a write.
func CheckStage(ctx context.Context, what string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s not sent: %w", what, err)
	}
	if !interactive(ctx) && !InStage(ctx) {
		return fmt.Errorf("%s: %w", what, ErrOutsideStage)
	}
	return nil
}

// The only values accepted by the private transports. Binding is to the
// actual command instance, not just its verb. Copies share the spent bit.
type command struct {
	ctx                   context.Context
	id, action, operation string
}
type permit struct {
	forCommand *command
	spent      *atomic.Bool
	snapshot   command
}

func (c *command) authorize() (*permit, error) {
	if err := CheckStage(c.ctx, c.operation); err != nil {
		return nil, err
	}
	if p := currentPolicy(c.ctx); p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.closed {
			return nil, ErrOutsideStage
		}
		if err := p.lifetime.Err(); err != nil {
			return nil, err
		}
		if p.refused != nil {
			return nil, p.refused
		}
		if p.id != c.id || p.action != c.action || c.id == "" || c.action == "" {
			return nil, fmt.Errorf("%s on %q: %w", c.operation, c.id, ErrOutsideStage)
		}
		if p.guard != nil {
			if err := p.guard(context.WithValue(c.ctx, operationKey{}, c.operation)); err != nil {
				p.refused = err
				return nil, err
			}
		}
	}
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	return c.ticket(), nil
}
func (c *command) ticket() *permit {
	// A caller may supply a non-comparable Context implementation.
	c.ctx = context.WithValue(c.ctx, operationKey{}, c.operation)
	return &permit{forCommand: c, spent: new(atomic.Bool), snapshot: *c}
}
func (c *command) consume(p *permit) error {
	if p == nil || p.forCommand != c || p.spent == nil || p.snapshot != *c || !p.spent.CompareAndSwap(false, true) {
		return ErrOutsideStage
	}
	if policy := currentPolicy(c.ctx); policy != nil {
		if policy.identityFailed.Load() {
			return adbserver.ErrIdentity
		}
		if err := policy.lifetime.Err(); err != nil {
			return err
		}
	}
	return c.ctx.Err()
}

// A preflight error is distinct from losing adb after submission. Only
// the former proves the device command could not have run.
var errNotSubmitted = errors.New("command not submitted")

// refusedBeforeSending says that err is a command's refusal by the stage
// rule or by the policy's guard, so the command never reached the device.
func refusedBeforeSending(ctx context.Context, err error) bool {
	if errors.Is(err, ErrOutsideStage) || errors.Is(err, errNotSubmitted) {
		return true
	}
	p := currentPolicy(ctx)
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refused != nil && errors.Is(err, p.refused)
}

type Staged struct {
	commit   func(context.Context) error
	cleanup  func()
	rollback func() error // release partially prepared resources on failure
}

// mutationGate lets host-wide work (restarting the adb server) exclude
// every device change: each Mutate holds it shared, Quiesce exclusive.
var mutationGate sync.RWMutex

// Quiesce takes the mutation gate exclusively, or fails at once while any
// device change is under way. While held, new changes wait for release.
func Quiesce() (release func(), ok bool) {
	if !mutationGate.TryLock() {
		return nil, false
	}
	var once sync.Once
	return func() { once.Do(mutationGate.Unlock) }, true
}

// Mutate installs the policy, not a blanket grant. Every transport call,
// including one made during preparation, must obtain its own permit.
// A rejected policy cannot be swallowed by a best-effort provider.
func Mutate(ctx context.Context, id, action string, guard func(context.Context) error, prepare func(context.Context) (Staged, error)) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if InStage(ctx) || (!interactive(ctx) && (guard == nil || id == "")) {
		return ErrOutsideStage
	}
	mutationGate.RLock()
	defer mutationGate.RUnlock()
	p := &policy{id: id, action: action, guard: guard}
	scoped, cancel := context.WithCancel(context.WithValue(ctx, policyKey{}, p))
	p.lifetime = scoped
	defer func() {
		cancel()
		p.mu.Lock()
		defer p.mu.Unlock()
		p.closed = true
		if p.identityFailed.Load() && !errors.Is(err, adbserver.ErrIdentity) {
			err = errors.Join(err, adbserver.ErrIdentity)
		}
		if p.refused != nil && !errors.Is(err, p.refused) {
			err = errors.Join(err, p.refused)
		}
	}()
	s, err := prepare(scoped)
	if s.rollback != nil {
		defer func() {
			if err != nil {
				if cleanupErr := s.rollback(); cleanupErr != nil {
					err = errors.Join(err, cleanupErr)
				}
			}
		}()
	}
	if s.cleanup != nil {
		defer s.cleanup()
	}
	if err != nil {
		return err
	}
	if err := scoped.Err(); err != nil {
		return err
	}
	if s.commit == nil {
		return nil
	}
	return s.commit(scoped)
}

// readAdb runs an adb command built at run time that only reads. It
// refuses one whose arguments would change the device, so a read path
// cannot become a write without going through mutatingAdb.
func readAdb(ctx context.Context, args ...string) (stdout, stderr []byte, err error) {
	for _, a := range args {
		if isMutatingAdbArg(a) {
			return nil, nil, fmt.Errorf("adb %q changes the device; it must go through mutatingAdb", strings.Join(args, " "))
		}
	}
	return adbProbe(ctx, args...)
}

// isMutatingAdbArg reports an adb argument (or shell command string)
// that changes the device. The source lint uses the same list.
func isMutatingAdbArg(s string) bool {
	switch s {
	case "install", "install-multiple", "uninstall", "push", "reverse", "monkey", "force-stop", "grant", "revoke",
		"tap", "swipe", "keyevent", "text", "statusbar", "rm", "mkdir", "reboot", "broadcast", "start", "clear", "emu":
		return true
	}
	for _, p := range []string{"am start", "am broadcast", "am force-stop", "settings put", "settings delete", "pm grant", "pm revoke", "pm clear", "input tap", "input swipe", "input keyevent", "input text", "rm -f", "monkey "} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// Unattended operations use the closed set of commands below. Arbitrary
// interactive adb commands have no action and cannot borrow a policy.
func mutatingAdb(ctx context.Context, what string, args ...string) ([]byte, []byte, error) {
	if len(args) < 3 || args[0] != "-s" {
		return nil, nil, ErrOutsideStage
	}
	id := args[1]
	action := ""
	switch what {
	case "warning broadcast":
		action = "warn"
	case "Play Protect setting":
		if !Unattended(ctx) {
			action = "install"
		}
	case "install", "APK staging", "staged APK removal", "OBB directory", "OBB push", "stale OBB removal":
		action = "install"
	case "port reverse removal":
		action = "reverse cleanup"
	case "port reverse", "permission grant", "launch":
		action = "launch"
	case "force-stop":
		action = "terminate"
	case "emulator shutdown":
		action = "shutdown"
	}
	if Unattended(ctx) && (!inventory.StableAndroidID(id) || !matchesWrite(what, args[2:])) {
		return nil, nil, ErrOutsideStage
	}
	c := newAdbCommand(command{ctx, id, action, what}, args)
	p, err := c.authorize()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errNotSubmitted, err)
	}
	return c.send(p)
}

// A caller cannot label a different command as a permitted operation.
func matchesWrite(what string, args []string) bool {
	prefix := func(p ...string) bool { return len(args) >= len(p) && slices.Equal(args[:len(p)], p) }
	switch what {
	case "install":
		if len(args) != 2 || args[0] != "shell" {
			return false
		}
		staging, _, _ := strings.Cut(strings.TrimPrefix(args[1], "pm install -r "), ";")
		return stagingAPKRE.MatchString(staging) && args[1] == pmInstallScript(staging, false)
	case "APK staging":
		return len(args) == 3 && prefix("push") && stagingAPKRE.MatchString(args[2])
	case "staged APK removal":
		return len(args) == 4 && prefix("shell", "rm", "-f") && stagingAPKRE.MatchString(args[3])
	case "OBB directory":
		return len(args) == 4 && prefix("shell", "mkdir", "-p")
	case "OBB push":
		return len(args) == 3 && prefix("push")
	case "stale OBB removal":
		return len(args) == 4 && prefix("shell", "rm", "-f")
	case "port reverse removal":
		return len(args) == 3 && prefix("reverse", "--remove") && reversePort.MatchString(args[2])
	case "port reverse":
		return len(args) == 4 && prefix("reverse", "--no-rebind") && args[2] == args[3] && reversePort.MatchString(args[2])
	case "permission grant":
		return len(args) == 5 && prefix("shell", "pm", "grant") && validPackageName(args[3]) && validPackageName(args[4])
	case "warning broadcast":
		return len(args) == 7 && prefix("shell", "am", "broadcast", "-a") && args[5] == "-p"
	case "launch":
		return prefix("shell", "monkey", "-p") || prefix("shell", "am", "start", "-a")
	case "force-stop":
		return len(args) == 4 && prefix("shell", "am", "force-stop") && validPackageName(args[3])
	case "emulator shutdown":
		return len(args) == 2 && prefix("emu", "kill")
	}
	return false
}

// noteContact logs each time spyder, on its own account, reaches a device
// (a check, a poll, a sample). Every one wakes a radio on a phone that may
// be on battery, so how often they happen is something to be able to read
// back from the log. It is not called for what a person asked for.
func noteContact(ctx context.Context, id, via, what string) {
	if Unattended(ctx) {
		slog.Info("device contact", "device", id, "via", via, "what", truncate(what, 60))
	}
}

// The unattended read surface is closed. Never pass a caller's arbitrary
// shell string through the interactive read helper.
func adbProbe(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	// The host census does not address a device. ConnectionID needs
	// it even when a standing watch is in unattended mode.
	if Unattended(ctx) && !slices.Equal(args, []string{"devices", "-l"}) {
		if len(args) < 3 || args[0] != "-s" || !inventory.StableAndroidID(args[1]) || !allowedProbe(args[2:]) {
			return nil, nil, ErrOutsideStage
		}
		if p := currentPolicy(ctx); p != nil && p.id != args[1] {
			return nil, nil, ErrOutsideStage
		}
	}
	if len(args) > 2 && args[0] == "-s" {
		if (isMutatingAdbArg(args[2]) && !listReverses(args[2:])) || args[2] == "forward" {
			return nil, nil, ErrOutsideStage
		}
		if args[2] == "shell" {
			for _, arg := range args[3:] {
				if isMutatingAdbArg(arg) || arg == "killall" {
					return nil, nil, ErrOutsideStage
				}
			}
		}
	}
	if len(args) >= 3 && args[0] == "-s" {
		noteContact(ctx, args[1], "adb", strings.Join(args[2:], " "))
	}
	ctx, cancel := boundedProbe(ctx, defaultProbeBound(args))
	defer cancel()
	c := newAdbCommand(command{ctx: ctx, operation: "probe"}, args)
	stdout, stderr, err := c.send(c.ticket())
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// adb is killed with no word on stderr, so the error alone is
		// "signal: killed". Say what happened, and keep the cause so
		// errors.Is(err, context.DeadlineExceeded) still holds.
		err = fmt.Errorf("adb %s timed out, the device or its link did not answer in time: %w", truncate(strings.Join(args, " "), 80), err)
	}
	return stdout, stderr, err
}

// adbProbeTimeout is the most one small adb read may take, whatever the
// caller's deadline. A read has no business taking longer: on 2026-12-23 reads of the Fold
// over Wi-Fi stalled for 25 s and then 77 s (and later 157 s) while its
// link died, with nothing to end them, and the stalled client was part
// of what wedged the shared adb server for every other device in the lab.
const adbProbeTimeout = 30 * time.Second

// adbBulkTimeout is the most a read that moves a lot of data may take,
// whatever the caller's deadline: a screenrecord file (up to about 90 MB), tombstones,
// a 16 MB logcat buffer, a screenshot, a uiautomator dump. Five minutes
// moves 90 MB at 300 kB/s, below any Wi-Fi link worth using, and still
// ends a transport that has stopped answering.
const adbBulkTimeout = 5 * time.Minute

// RecordStopBudget is how long record_stop waits for a recording to
// finish: the local adb shell's exit (up to 15 s, then killed), the
// pull of the file (adbBulkTimeout) and the device-side cleanup
// (adbProbeTimeout), plus a margin. It must outlast the pull, or the
// tool reports a timeout while the file is still arriving.
const RecordStopBudget = 15*time.Second + adbBulkTimeout + adbProbeTimeout + 10*time.Second

// installCheckTimeout bounds each read of the unattended install's
// prerequisite check (`settings get`, `dumpsys user`), whatever the
// caller's deadline: small answers from a settled device, so a slower one
// means a failing link.
const installCheckTimeout = 10 * time.Second

// defaultProbeBound is the cap on a read, by what the read moves.
func defaultProbeBound(args []string) time.Duration {
	for _, a := range args {
		switch a {
		case "pull", "logcat", "exec-out", "screencap":
			return adbBulkTimeout
		}
	}
	return adbProbeTimeout
}

// boundedProbe is ctx with an effective deadline of min(caller's, d from
// now): a caller's shorter deadline is kept, a longer one (or none) is
// cut to d. The tools' budgets reach ten minutes (a pending action runs
// under maxExecDuration), and a dead link must not hold an adb client,
// and with it the shared adb server, for that long. d is the most a read
// of that kind has any reason to take: 10 s for the install check, 30 s
// for a small read, five minutes for a bulk one. A bulk read whose caller
// allowed longer than five minutes is cut to five too: a 90 MB pull fits
// in that at 300 kB/s, and the round-1 concern (pulls cut at 30 s) is
// answered by the five-minute class, not by trusting the caller.
func boundedProbe(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= d {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func listReverses(a []string) bool { return len(a) == 2 && a[0] == "reverse" && a[1] == "--list" }

var reversePort = regexp.MustCompile(`^tcp:[0-9]{1,5}$`)
var logStart = regexp.MustCompile(`^[0-9]+[.][0-9]{3}$`)
var logUID = regexp.MustCompile(`^--uid=[0-9]+$`)

func allowedProbe(a []string) bool {
	if listReverses(a) {
		return true
	}
	if len(a) >= 2 && a[0] == "logcat" {
		prefix := a[:len(a)-2]
		return (slices.Equal(prefix, []string{"logcat", "-d", "-v", "epoch", "-T"}) ||
			slices.Equal(prefix, []string{"logcat", "-b", "crash", "-d", "-v", "threadtime", "-T"})) &&
			logStart.MatchString(a[len(a)-2]) && logUID.MatchString(a[len(a)-1])
	}
	if len(a) < 2 || a[0] != "shell" {
		return false
	}
	last := a[len(a)-1]
	switch a[1] {
	case androidForegroundScript + "; " + androidActivityScript, androidUsableScript, androidAudioScript, `echo "boot_completed=$(getprop sys.boot_completed)"`:
		return len(a) == 2
	case "ls":
		return len(a) == 3 && strings.HasPrefix(last, "/sdcard/Android/obb/") && validPackageName(strings.TrimPrefix(last, "/sdcard/Android/obb/"))
	case "settings":
		if len(a) == 5 && a[2] == "get" && a[3] == "global" {
			for _, setting := range installSettings {
				if last == setting[0] {
					return true
				}
			}
		}
		return false
	case "getprop":
		return len(a) == 3 && (last == "ro.build.version.release" || last == "ro.build.id")
	case "dumpsys":
		return (len(a) == 4 && a[2] == "package" && validPackageName(last)) || (len(a) == 3 && a[2] == "user")
	case "pidof":
		return len(a) == 3 && validPackageName(last)
	case "cmd":
		return len(a) >= 3 && validPackageName(last) && (slices.Equal(a[2:len(a)-1], []string{"package", "list", "packages", "-U"}) || slices.Equal(a[2:len(a)-1], []string{"package", "resolve-activity", "--brief", "-a", "android.intent.action.MAIN", "-c", "android.intent.category.LAUNCHER"}))
	}
	if len(a) != 2 {
		return false
	}
	if pkg, _, ok := strings.Cut(strings.TrimPrefix(last, "pidof "), " "); ok && validPackageName(pkg) && last == "pidof "+pkg+" >/dev/null && echo RUNNING || echo NOT_RUNNING" {
		return true
	}
	// The audio probes (AudioInUse): an app's BusyFile and its audio
	// app-op and uid, each for one package named in full.
	if rest, ok := strings.CutPrefix(last, "cat /sdcard/Android/data/"); ok {
		pkg, _, _ := strings.Cut(rest, "/")
		return validPackageName(pkg) && last == androidBusyScript(pkg)
	}
	if rest, ok := strings.CutPrefix(last, "cmd appops get "); ok {
		pkg, _, _ := strings.Cut(rest, " ")
		return validPackageName(pkg) && last == androidAppAudioScript(pkg)
	}
	if _, tail, ok := strings.Cut(last, "pm list packages "); ok {
		pkg, _, _ := strings.Cut(tail, " ")
		return validPackageName(pkg) && (last == androidPackageScript(pkg) || last == androidAPKScript(pkg))
	}
	return false
}

func startRecordingCommand(id string, cmd *exec.Cmd) error {
	c := command{manualRequest(), id, "record", "record"}
	p, err := c.authorize()
	if err != nil {
		return err
	}
	return c.startRecording(p, cmd)
}
func (c *command) startRecording(p *permit, cmd *exec.Cmd) error {
	if err := c.consume(p); err != nil {
		return err
	}
	return cmd.Start()
}
