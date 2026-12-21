// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// CoreDevice can route to a paired iPad that usbmux cannot see. An
// available device normally has *no* open tunnel. Ask CoreDevice to
// distinguish availability from mere pairing before inspecting its JSON.
const IOSDiscoveryInterval = 15 * time.Second

var lockedNetwork sync.Map // UDID to *networkLockProbe

// A forced refresh is honoured at most this often. A Bonjour arrival is
// untrusted (any host on the LAN can advertise one, and each interface
// repeats it), and several waiters share this census.
const censusMinGap = 5 * time.Second

// listNetwork is the CoreDevice census, replaceable in tests.
var listNetwork = func(ctx context.Context) ([]byte, []byte, error) {
	return runDevicectlContext(ctx, "list", "devices", "--filter", "state == 'available (paired)' OR state == 'connected'", "-q", "-j", "-")
}

var networkIOS struct {
	sync.Mutex
	until time.Time
	last  time.Time
	ids   map[string]bool
	err   error
	// present is who the last successful census saw; generation counts,
	// per phone, the times such a census found it gone (IOSNetworkLink).
	present    map[string]bool
	generation map[string]int
}

func IOSNetworkAvailable(ctx context.Context, id string, refresh bool) (bool, error) {
	networkIOS.Lock()
	defer networkIOS.Unlock()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	now := time.Now()
	if (refresh && now.Sub(networkIOS.last) >= censusMinGap) || now.After(networkIOS.until) {
		probe, cancel := context.WithTimeout(ctx, devicectlListTimeout)
		defer cancel()
		data, stderr, err := listNetwork(probe)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			networkIOS.ids = nil
			networkIOS.err = fmt.Errorf("CoreDevice discovery: %w: %s", err, truncate(string(stderr), 200))
		} else {
			networkIOS.ids, networkIOS.err = networkDevices(data)
		}
		if networkIOS.err == nil {
			if networkIOS.generation == nil {
				networkIOS.generation = map[string]int{}
			}
			for gone := range networkIOS.present {
				if !networkIOS.ids[gone] {
					networkIOS.generation[gone]++
				}
			}
			networkIOS.present = networkIOS.ids
			// Only a successful census can establish absence. Bonjour replay,
			// another phone arriving and discovery errors are not wake signals.
			lockedNetwork.Range(func(key, value any) bool {
				if !networkIOS.ids[key.(string)] {
					value.(*networkLockProbe).away.Store(true)
				}
				return true
			})
		}
		networkIOS.last = time.Now()
		networkIOS.until = networkIOS.last.Add(IOSDiscoveryInterval)
	}
	return networkIOS.ids[id], networkIOS.err
}

func networkDevices(data []byte) (map[string]bool, error) {
	var list struct {
		Result struct {
			Devices []struct {
				Properties struct {
					Hardware   struct{ UDID, Reality string }
					Connection struct{ TransportType, PairingState string }
				}
			}
		}
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	if list.Result.Devices == nil {
		return nil, errors.New("missing CoreDevice census")
	}
	ids := make(map[string]bool)
	for _, d := range list.Result.Devices {
		h, c := d.Properties.Hardware, d.Properties.Connection
		if h.UDID != "" && h.Reality == "physical" && c.TransportType == "localNetwork" && c.PairingState == "paired" {
			ids[h.UDID] = true
		}
	}
	return ids, nil
}

func networkRoute(ctx context.Context, id string) bool {
	if !WirelessAllowed(ctx) || !Unattended(ctx) {
		return false
	}
	ok, _ := IOSNetworkAvailable(ctx, id, false) // Otherwise use the normal USB provider.
	return ok
}

type coreApp struct{ BundleIdentifier, BundleVersion, Name, Version, URL string }

func coreInfo(ctx context.Context, id, kind string, dst any) error {
	data, stderr, err := runDevicectlContext(ctx, "device", "info", kind, "--device", id, "-q", "-j", "-")
	if err != nil {
		return fmt.Errorf("CoreDevice %s: %w: %s", kind, err, truncate(string(stderr), 300))
	}
	return json.Unmarshal(data, dst)
}

func coreApps(ctx context.Context, id string) (map[string]coreApp, error) {
	var list struct{ Result struct{ Apps []coreApp } }
	if err := coreInfo(ctx, id, "apps", &list); err != nil {
		return nil, err
	}
	if list.Result.Apps == nil {
		return nil, errors.New("missing CoreDevice apps")
	}
	apps := map[string]coreApp{}
	for _, app := range list.Result.Apps {
		apps[app.BundleIdentifier] = app
	}
	return apps, nil
}

type coreProcess struct {
	Executable        string
	ProcessIdentifier int
}

func coreProcesses(ctx context.Context, id string) ([]coreProcess, error) {
	var list struct {
		Result struct{ RunningProcesses []coreProcess }
	}
	if err := coreInfo(ctx, id, "processes", &list); err != nil {
		return nil, err
	}
	return list.Result.RunningProcesses, nil
}

// Match the exact installation directory, never an executable basename.
// An incomplete census cannot establish silence.
func corePID(app coreApp, procs []coreProcess) (int, error) {
	root, err := url.Parse(app.URL)
	if err != nil || root.Scheme != "file" || !strings.HasSuffix(root.Path, ".app/") || len(procs) == 0 {
		return 0, errors.New("incomplete CoreDevice process identity")
	}
	for _, p := range procs {
		u, err := url.Parse(p.Executable)
		if err != nil || u.Scheme != "file" || u.Path == "" || p.ProcessIdentifier <= 0 {
			return 0, errors.New("incomplete CoreDevice process")
		}
		if strings.HasPrefix(u.Path, root.Path) {
			return p.ProcessIdentifier, nil
		}
	}
	return 0, errIOSAppStopped
}

func coreAudio(ctx context.Context, id string, packages []string) ([]AudioUse, error) {
	apps, err := coreApps(ctx, id)
	if err != nil {
		return nil, err
	}
	procs, err := coreProcesses(ctx, id)
	if err != nil {
		return nil, err
	}
	var uses []AudioUse
	for _, pkg := range packages {
		app, ok := apps[pkg]
		if !ok {
			uses = append(uses, iosBusyVerdict(pkg, "", errNotInstalled, time.Now()))
			continue
		}
		_, err := corePID(app, procs)
		if errors.Is(err, errIOSAppStopped) {
			uses = append(uses, AudioUse{Package: pkg, Kind: AudioSilent, Source: AudioFromSystem, Detail: "the installed app is not running"})
			continue
		}
		if err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp("", "spyder-audio-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, BusyFile)
		_, _, err = runDevicectlContext(ctx, "device", "copy", "from", "--device", id, "--domain-type", "appDataContainer", "--domain-identifier", pkg, "--source", "Documents/"+BusyFile, "--destination", path)
		if err != nil {
			return nil, fmt.Errorf("cannot verify %s audio over Wi-Fi: %w", pkg, err)
		}
		data, err := os.ReadFile(path)
		if len(data) > busyFileMaxBytes {
			return nil, errors.New("oversized audio status")
		}
		uses = append(uses, iosBusyVerdict(pkg, string(data), err, time.Now()))
	}
	return uses, nil
}

// coreInstallSeconds bounds an install over Wi-Fi. The 30 s that bounds a
// listing or a launch would kill a build still in transit.
const coreInstallSeconds = 600

func coreChange(id, action, arg string, env map[string]string) Staged {
	return Staged{commit: func(ctx context.Context) error {
		args := []string{"device", "install", "app", "--device", id, arg}
		if action == "launch" {
			args = []string{"device", "process", "launch", "--device", id}
			if len(env) > 0 {
				data, err := json.Marshal(env)
				if err != nil {
					return err
				}
				args = append(args, "--environment-variables", string(data))
			}
			args = append(args, arg)
		}
		c := command{ctx, id, action, action}
		p, err := c.authorize()
		if err != nil {
			return err
		}
		if err := c.consume(p); err != nil {
			return err
		}
		run := runDevicectlContext
		if action == "install" {
			run = func(ctx context.Context, args ...string) ([]byte, []byte, error) {
				return runDevicectlFor(ctx, coreInstallSeconds, args...)
			}
		}
		_, stderr, err := run(ctx, args...)
		if err != nil {
			return fmt.Errorf("CoreDevice %s on %s: %w: %s", action, id, err, truncate(string(stderr), 400))
		}
		return nil
	}}
}

// An unlock need not change discovery. Bound the blind wait to two
// minutes, with faster checks after a confirmed return to the network.
const (
	lockedRetry    = 2 * time.Minute
	failedRetry    = 10 * time.Minute
	returnRetry    = 9 * time.Second
	returnWindow   = time.Minute
	returnCooldown = 10 * time.Minute
)

type networkLockProbe struct {
	sync.Mutex
	link             string // an Android phone's adb transport when last probed
	away             atomic.Bool
	burstStart, next time.Time
	reason           string
	err              error
}

func (p *networkLockProbe) due(now time.Time) bool {
	if p.away.Swap(false) && now.Sub(p.burstStart) >= returnCooldown {
		p.burstStart = now
		return true
	}
	return !now.Before(p.next)
}

func (p *networkLockProbe) record(now time.Time, reason string, err error) {
	p.recordAfter(now, reason, err, failedRetry)
}

// recordAfter is record with the wait that follows a failed probe.
func (p *networkLockProbe) recordAfter(now time.Time, reason string, err error, failed time.Duration) {
	p.reason, p.err = reason, err
	delay := lockedRetry
	if err != nil {
		delay = failed
	} else if now.Sub(p.burstStart) < returnWindow {
		delay = returnRetry
	}
	p.next = now.Add(delay)
}

// IOSNetworkLink stands in for a phone's attachment while it is only on
// the network: it names the stretch of presence the census last saw, and
// changes when the phone leaves and returns. "" when the phone is not
// there or cannot be asked, and for a manual request. It asks the host's
// CoreDevice, never the phone.
func IOSNetworkLink(ctx context.Context, id string) string {
	if !WirelessAllowed(ctx) || !Unattended(ctx) {
		return ""
	}
	if ok, _ := IOSNetworkAvailable(ctx, id, false); !ok {
		return ""
	}
	networkIOS.Lock()
	defer networkIOS.Unlock()
	return fmt.Sprintf("ios:net:%d", networkIOS.generation[id])
}
