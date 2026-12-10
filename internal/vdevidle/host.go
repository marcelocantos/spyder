// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package vdevidle

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Host is the machine as the watcher sees it. Each probe may fail; a
// failed probe counts as "no signal", never as permission to halt.
type Host struct {
	// PS returns ps output for PSArgs.
	PS func(ctx context.Context) (string, error)
	// SimNames maps booted simulators' UDIDs (upper case) to names.
	SimNames func(ctx context.Context) (map[string]string, error)
	// EmulatorSerial asks an emulator which AVD it is for each running
	// emulator serial: AVD name → serial.
	EmulatorSerials func(ctx context.Context) (map[string]string, error)
	// Frontmost returns the frontmost application's bundle id and name.
	Frontmost func(ctx context.Context) (bundleID, name string)
	// HIDIdle is how long since the user last touched a keyboard,
	// mouse or trackpad.
	HIDIdle func(ctx context.Context) (time.Duration, bool)
	// Pressure reports whether the host is under CPU or memory pressure,
	// and why.
	Pressure func(ctx context.Context) (bool, string)
	// Lab lists the cv jobs holding the lab pool.
	Lab func(ctx context.Context) []LabJob
	// Footprint is a process's physical footprint in bytes. Nil, or
	// false for a process, falls back to the resident set.
	Footprint func(pid int) (int64, bool)
	// PeerPIDs returns the local processes holding the far end of a TCP
	// connection to spyder whose remote address spyder sees as addr
	// ("127.0.0.1:53211"). A non-loopback addr has none.
	PeerPIDs func(ctx context.Context, addr string) []int
}

// LabJob is a cv job holding the lab pool.
type LabJob struct {
	Label string // "cv job 12 (ge rotate checks)"
	PID   int    // the job's process; its tree is the job's
}

const probeTimeout = 10 * time.Second

func run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

// lookTool finds name on PATH or in extra directories (the LaunchAgent's
// PATH lacks ~/.local/bin and the Android SDK).
func lookTool(name string, extra ...string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range extra {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// SystemHost probes this Mac. loadmonURL is loadmon's base URL ("" skips
// it).
func SystemHost(loadmonURL string) Host {
	home, _ := os.UserHomeDir()
	adbDirs := []string{"/opt/homebrew/bin", filepath.Join(home, "Library", "Android", "sdk", "platform-tools")}
	for _, env := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if d := os.Getenv(env); d != "" {
			adbDirs = append(adbDirs, filepath.Join(d, "platform-tools"))
		}
	}
	return Host{
		PS: func(ctx context.Context) (string, error) { return run(ctx, "ps", PSArgs...) },
		SimNames: func(ctx context.Context) (map[string]string, error) {
			out, err := run(ctx, "xcrun", "simctl", "list", "devices", "booted", "--json")
			if err != nil {
				return nil, err
			}
			var raw struct {
				Devices map[string][]struct {
					UDID, Name, State string
				} `json:"devices"`
			}
			if err := json.Unmarshal([]byte(out), &raw); err != nil {
				return nil, err
			}
			names := map[string]string{}
			for _, devs := range raw.Devices {
				for _, d := range devs {
					names[strings.ToUpper(d.UDID)] = d.Name
				}
			}
			return names, nil
		},
		EmulatorSerials: func(ctx context.Context) (map[string]string, error) {
			adb := lookTool("adb", adbDirs...)
			if adb == "" {
				return nil, exec.ErrNotFound
			}
			out, err := run(ctx, adb, "devices")
			if err != nil {
				return nil, err
			}
			serials := map[string]string{}
			for _, line := range strings.Split(out, "\n") {
				s, _, _ := strings.Cut(line, "\t")
				if !strings.HasPrefix(s, "emulator-") {
					continue
				}
				name, err := run(ctx, adb, "-s", s, "emu", "avd", "name")
				if err != nil {
					continue
				}
				first, _, _ := strings.Cut(strings.TrimSpace(name), "\n")
				if first = strings.TrimSpace(first); first != "" {
					serials[first] = s
				}
			}
			return serials, nil
		},
		Frontmost: func(ctx context.Context) (string, string) {
			asn, err := run(ctx, "lsappinfo", "front")
			if err != nil {
				return "", ""
			}
			out, err := run(ctx, "lsappinfo", "info", "-only", "bundleid", strings.TrimSpace(asn))
			bundle := ""
			if err == nil {
				bundle = quoted(out, "bundleID")
			}
			out, err = run(ctx, "lsappinfo", "info", "-only", "name", strings.TrimSpace(asn))
			name := ""
			if err == nil {
				name = quoted(out, "LSDisplayName")
			}
			return bundle, name
		},
		HIDIdle: func(ctx context.Context) (time.Duration, bool) {
			out, err := run(ctx, "ioreg", "-c", "IOHIDSystem", "-d", "4")
			if err != nil {
				return 0, false
			}
			m := hidIdleRE.FindStringSubmatch(out)
			if m == nil {
				return 0, false
			}
			ns, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil {
				return 0, false
			}
			return time.Duration(ns), true
		},
		Pressure: func(ctx context.Context) (bool, string) {
			return loadmonPressure(ctx, loadmonURL)
		},
		Lab: func(ctx context.Context) []LabJob {
			cv := lookTool("cv", filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin")
			if cv == "" {
				return nil
			}
			out, err := run(ctx, cv, "-pools", "-json")
			if err != nil {
				return nil
			}
			return labHolders(out)
		},
		Footprint: footprint,
		PeerPIDs: func(ctx context.Context, addr string) []int {
			ap, err := netip.ParseAddrPort(addr)
			if err != nil || !ap.Addr().IsLoopback() {
				return nil
			}
			// Every process with a TCP socket on that port: the peer
			// (local port) and spyder (remote port); the caller drops
			// spyder.
			out, err := run(ctx, "lsof", "-nP", "-a", "-iTCP:"+strconv.Itoa(int(ap.Port())), "-sTCP:ESTABLISHED", "-Fp")
			if err != nil {
				return nil
			}
			return lsofPIDs(out)
		},
	}
}

// lsofPIDs reads the pids from lsof -Fp output ("p1234" lines).
func lsofPIDs(out string) []int {
	var pids []int
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "p"); ok {
			if pid, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && pid != os.Getpid() {
				pids = append(pids, pid)
			}
		}
	}
	return pids
}

var hidIdleRE = regexp.MustCompile(`"HIDIdleTime" = (\d+)`)

// quoted pulls key="value" out of lsappinfo output.
func quoted(out, key string) string {
	i := strings.Index(out, key+"=\"")
	if i < 0 {
		return ""
	}
	rest := out[i+len(key)+2:]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}

// labHolders reads `cv -pools -json` and lists the lab pool's holders.
func labHolders(out string) []LabJob {
	var pools []struct {
		Name    string `json:"name"`
		Holders []struct {
			Owner string `json:"owner"`
			JobID string `json:"job_id"`
			PID   int    `json:"pid"`
		} `json:"holders"`
	}
	if err := json.Unmarshal([]byte(out), &pools); err != nil {
		return nil
	}
	var jobs []LabJob
	for _, p := range pools {
		if p.Name != "lab" {
			continue
		}
		for _, h := range p.Holders {
			jobs = append(jobs, LabJob{Label: "cv job " + h.JobID + " (" + h.Owner + ")", PID: h.PID})
		}
	}
	return jobs
}

// Pressure thresholds on loadmon's host-wide percentages.
const (
	pressureCPU = 85.0
	pressureMem = 85.0
)

// loadmonPressure reads loadmon's /health line ("ok cpu=35.5 … mem=39.6
// …"). An unreachable loadmon means no pressure signal.
func loadmonPressure(ctx context.Context, base string) (bool, string) {
	if base == "" {
		return false, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/health", nil)
	if err != nil {
		return false, ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return parseLoadmonHealth(string(body))
}

func parseLoadmonHealth(line string) (bool, string) {
	var why []string
	for _, f := range strings.Fields(line) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		x, err := strconv.ParseFloat(v, 64)
		if err != nil {
			continue
		}
		switch {
		case k == "cpu" && x >= pressureCPU, k == "mem" && x >= pressureMem:
			why = append(why, f)
		}
	}
	return len(why) > 0, strings.Join(why, " ")
}
