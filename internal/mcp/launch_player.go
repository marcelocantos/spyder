// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/streamrelay"
)

// Default player package id across platforms (🎯T100.3).
const playerBundleID = "com.spyder.player"

func playerBundleIDForVariant(platform, variant string) string {
	if strings.EqualFold(platform, "ios") {
		switch variant {
		case "landscape":
			return "com.spyder.player.land"
		case "portrait":
			return "com.spyder.player.port"
		}
	}
	return playerBundleID
}

// Player artifact path env overrides (optional).
const (
	envPlayerIOSPath     = "SPYDER_PLAYER_IOS"
	envPlayerAndroidPath = "SPYDER_PLAYER_ANDROID"
	envPlayerDesktopPath = "SPYDER_PLAYER_DESKTOP"
)

// launchPlayerResult is the JSON payload for launch_player.
type launchPlayerResult struct {
	Device     string `json:"device"`
	Platform   string `json:"platform"`
	Server     string `json:"server"`
	StreamAddr string `json:"stream_addr"`
	BundleID   string `json:"bundle_id"`
	PID        int    `json:"pid,omitempty"`
	Path       string `json:"path,omitempty"`
	Variant    string `json:"variant,omitempty"` // portrait|landscape|any
	TouchProbe bool   `json:"touch_probe,omitempty"`
	// ParitySeq is the frame the player saves as a PNG (parity_seq); fetch
	// it with pull_parity_frame. ParityPath is where it lands in the app's
	// container (ge 🎯T204.8).
	ParitySeq  *int   `json:"parity_seq,omitempty"`
	ParityPath string `json:"parity_container_path,omitempty"`
}

// StreamServers is satisfied by *streamrelay.Relay (optional wiring).
type StreamServers interface {
	Servers() []streamrelay.ServerInfo
	ServerOrientation(name string) string
}

// handleLaunchPlayer deploys/launches the spyder player with only device
// and optional server name — injects stream host:port and server name
// via platform-correct env (🎯T100.3).
func (h *Handler) handleLaunchPlayer(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleLaunchPlayerContext(device.WithInteractive(context.Background()), args)
}
func (h *Handler) handleLaunchPlayerContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	serverName := optString(args, "server")
	owner := optString(args, "owner")
	pathOverride := optString(args, "path")
	touchProbe := optBoolArg(args, "touch_probe", false)
	variantArg := strings.ToLower(optString(args, "variant"))
	if variantArg != "" && variantArg != "portrait" && variantArg != "landscape" && variantArg != "any" {
		return toolErr("launch_player: variant %q: want portrait, landscape or any", variantArg)
	}
	var paritySeq *int
	if _, ok := args["parity_seq"]; ok {
		n, err := requireInt(args, "parity_seq")
		if err != nil {
			return toolErr("launch_player: %v", err)
		}
		if n < 0 {
			return toolErr("launch_player: parity_seq must be >= 0")
		}
		paritySeq = &n
	}

	h.mu.Lock()
	if res := h.authorize(dev, owner); res != nil {
		h.mu.Unlock()
		return res, nil
	}
	adapter, platform, id, err := h.resolveAdapter(dev)
	if err != nil {
		h.mu.Unlock()
		return toolErr("%v", err)
	}
	h.mu.Unlock()

	// Resolve server name from catalogue when omitted.
	serverName, err = h.resolveStreamServerName(serverName)
	if err != nil {
		return toolErr("launch_player: %v", err)
	}

	streamAddr, fwdCleanup, err := setupPlayerRelayForward(adapter, platform, id, h.relayPorts())
	if err != nil {
		return toolErr("launch_player: stream forward: %v", err)
	}
	h.playerForwards.replace(id, fwdCleanup)

	// portrait|landscape|any: the caller's choice, else what the server
	// advertised in its sideband hello (🎯T100.4), else any. On an iPad in a
	// windowing mode the Any player cannot rotate itself, so a landscape
	// game needs the landscape variant (ge 🎯T204.8 iPad cell).
	variant := h.orientationVariant(serverName)
	if variantArg != "" {
		variant = variantArg
	}
	path, err := resolvePlayerPathForDevice(platform, id, pathOverride, variant)
	if err != nil {
		h.playerForwards.cleanup(id)
		return toolErr("launch_player: %v", err)
	}

	env := playerLaunchEnv(streamAddr, serverName, touchProbe, paritySeq)
	parityPath := ""
	if paritySeq != nil {
		parityPath = parityContainerPath(platform, *paritySeq)
	}

	// Prefer deploy when we have an artifact path; desktop may launch binary.
	bundleID := playerBundleIDForVariant(platform, variant)
	if path != "" {
		envAny := make(map[string]any, len(env))
		for k, v := range env {
			envAny[k] = v
		}
		// Install + launch via internal deploy (allowPlayer): public deploy_app
		// rejects the player package so STREAM_ADDR cannot be skipped.
		deployRes, derr := h.deployAppContext(ctx, map[string]any{
			"device":    dev,
			"path":      path,
			"bundle_id": bundleID,
			"owner":     owner,
			"env":       envAny,
		}, true /*allowPlayer*/)
		if derr != nil {
			h.playerForwards.cleanup(id)
			return nil, derr
		}
		if deployRes != nil && deployRes.IsError {
			h.playerForwards.cleanup(id)
			return deployRes, nil
		}
		// Parse pid from deploy JSON when present.
		pid := 0
		// handleDeployApp returns toolJSON(deployResult) — extract via redeploy.
		// Call wait for pid as a second check.
		if p, perr := adapter.AppPID(id, bundleID); perr == nil {
			pid = p
		}
		return toolJSON(launchPlayerResult{
			Device:     dev,
			Platform:   platform,
			Server:     serverName,
			StreamAddr: streamAddr,
			BundleID:   bundleID,
			PID:        pid,
			Path:       path,
			Variant:    variant,
			TouchProbe: touchProbe,
			ParitySeq:  paritySeq,
			ParityPath: parityPath,
		})
	}

	// No path: launch already-installed player.
	env, err = h.ensureAppChannelEnv(ctx, env, platform, id, bundleID)
	if err != nil {
		h.playerForwards.cleanup(id)
		return toolErr("launch_player: %v", err)
	}
	grantPlayerPermissions(ctx, adapter, id, bundleID)
	if err := device.LaunchAppContext(ctx, adapter, id, bundleID, env); err != nil {
		h.playerForwards.cleanup(id)
		return toolErr("launch_player: launch %s on %s: %v", bundleID, dev, err)
	}
	pid, _ := adapter.AppPID(id, bundleID)
	return toolJSON(launchPlayerResult{
		Device:     dev,
		Platform:   platform,
		Server:     serverName,
		StreamAddr: streamAddr,
		BundleID:   bundleID,
		PID:        pid,
		Variant:    variant,
		TouchProbe: touchProbe,
		ParitySeq:  paritySeq,
		ParityPath: parityPath,
	})
}

// playerLaunchEnv is the player's launch environment. Stream inject keys
// come in both spellings: the iOS Documents path and argv use STREAM_ADDR
// uppercase, Android intent extras use stream_addr lowercase. The opt-in
// probes (ge 🎯T128.11 touch_probe, 🎯T204.8 parity_seq) are SPYDER_* env,
// which Android passes as extras and a physical iPhone as
// Documents/spyder_env.
func playerLaunchEnv(streamAddr, serverName string, touchProbe bool, paritySeq *int) map[string]string {
	env := map[string]string{
		"STREAM_ADDR": streamAddr,
		"SERVER_NAME": serverName,
		"stream_addr": streamAddr,
		"server_name": serverName,
	}
	if touchProbe {
		env["SPYDER_TOUCH_PROBE"] = "1"
	}
	if paritySeq != nil {
		env["SPYDER_PARITY_SEQ"] = strconv.Itoa(*paritySeq)
	}
	return env
}

func (h *Handler) resolveStreamServerName(requested string) (string, error) {
	if requested != "" {
		// If catalogue is wired, verify the name exists when servers are known.
		if h.streamRelay != nil {
			servers := h.streamRelay.Servers()
			if len(servers) > 0 {
				for _, s := range servers {
					if s.Name == requested {
						return requested, nil
					}
				}
				return "", fmt.Errorf("server %q not registered; catalogue: %s", requested, serverNames(servers))
			}
		}
		return requested, nil
	}
	if h.streamRelay == nil {
		return "", fmt.Errorf("server name required (stream relay not wired; cannot auto-pick)")
	}
	servers := h.streamRelay.Servers()
	switch len(servers) {
	case 0:
		return "", fmt.Errorf("no streaming servers registered; start a game server or pass server=")
	case 1:
		return servers[0].Name, nil
	default:
		return "", fmt.Errorf("multiple streaming servers registered (%s); pass server=", serverNames(servers))
	}
}

func serverNames(servers []streamrelay.ServerInfo) string {
	parts := make([]string, 0, len(servers))
	for _, s := range servers {
		parts = append(parts, s.Name)
	}
	return strings.Join(parts, ", ")
}

// relayPorts is where a player can reach the relay: the device relay
// listener for devices, the control port for players on this Mac.
func (h *Handler) relayPorts() relayPorts {
	p := relayPorts{Control: h.streamPort()}
	if h != nil {
		h.deviceRelayMu.Lock()
		p.Device, p.DeviceErr = h.deviceRelayPort, h.deviceRelayErr
		h.deviceRelayMu.Unlock()
	}
	return p
}

// SetDeviceRelayHandler records the handler the device relay listener
// serves (the player's relay route only).
func (h *Handler) SetDeviceRelayHandler(handler http.Handler) {
	if h != nil {
		h.deviceRelayHandler = handler
	}
}

// DeviceRelayHandler is the handler for the device relay listener, or nil.
func (h *Handler) DeviceRelayHandler() http.Handler {
	if h == nil {
		return nil
	}
	return h.deviceRelayHandler
}

// SetDeviceRelayPort records the device relay listener's port, or why
// there is none.
func (h *Handler) SetDeviceRelayPort(port int, err error) {
	if h == nil {
		return
	}
	h.deviceRelayMu.Lock()
	h.deviceRelayPort, h.deviceRelayErr = port, err
	h.deviceRelayMu.Unlock()
}

func (h *Handler) streamPort() int {
	if h != nil && h.streamListenPort > 0 {
		return h.streamListenPort
	}
	return 3030
}

// orientationVariant returns portrait|landscape|any from sideband advertisement
// when available (🎯T100.4); defaults to any.
func (h *Handler) orientationVariant(serverName string) string {
	if h == nil || h.streamRelay == nil {
		return "any"
	}
	if v := h.streamRelay.ServerOrientation(serverName); v != "" {
		return v
	}
	return "any"
}

// resolvePlayerPath picks the player artifact for platform + orientation variant.
func resolvePlayerPath(platform, override, variant string) (string, error) {
	return resolvePlayerPathForDevice(platform, "", override, variant)
}

func resolvePlayerPathForDevice(platform, deviceID, override, variant string) (string, error) {
	if override != "" {
		if _, err := os.Stat(override); err != nil {
			return "", fmt.Errorf("path %q: %w", override, err)
		}
		return override, nil
	}
	candidates := playerPathCandidatesForDevice(platform, deviceID, variant)
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	// Desktop can launch via PATH / already-installed; mobile needs an artifact.
	if strings.EqualFold(platform, "desktop") {
		return "", nil
	}
	return "", fmt.Errorf("no player artifact found for platform=%s variant=%s (set path= or %s/%s)",
		platform, variant, envPlayerIOSPath, envPlayerAndroidPath)
}

// playerLibexecDir returns the production install layout's player-artifact
// directory: <real-exe-dir>/../libexec/spyder/player. Homebrew installs
// spyder's flat bin/ as a symlink into the Cellar; EvalSymlinks resolves it
// so the libexec sibling is found relative to the real binary location —
// same pattern as resolveIOSTunnelBinary's libexec/spyder/ios lookup
// (internal/daemon/daemon.go) and doctor.go's bundled-binary search.
// Returns "" when the running binary's location cannot be determined
// (e.g. under `go test`), so callers fall through to the next candidate.
func playerLibexecDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Join(filepath.Dir(exe), "..", "libexec", "spyder", "player")
}

// playerPathCandidates returns artifact paths in resolution-order (🎯T102):
// env override, then the Homebrew/Cellar install layout (libexec/spyder/
// player/), then repo-relative dev build outputs. resolvePlayerPath's
// override= parameter is checked ahead of all of these by the caller.
func playerPathCandidates(platform, variant string) []string {
	return playerPathCandidatesForDevice(platform, "", variant)
}

func playerPathCandidatesForDevice(platform, deviceID, variant string) []string {
	cwd, _ := os.Getwd()
	libexec := playerLibexecDir()
	switch strings.ToLower(platform) {
	case "ios":
		env := os.Getenv(envPlayerIOSPath)
		var paths []string
		if env != "" {
			paths = append(paths, env)
		}
		sdkSuffix := "iphoneos"
		if deviceID != "" && device.IsSimulatorID(deviceID) {
			sdkSuffix = "iphonesimulator"
		}
		if libexec != "" && sdkSuffix == "iphoneos" {
			switch variant {
			case "portrait":
				paths = append(paths, filepath.Join(libexec, "ios", "PlayerPort.app"))
			case "landscape":
				paths = append(paths, filepath.Join(libexec, "ios", "PlayerLand.app"))
			}
			paths = append(paths, filepath.Join(libexec, "ios", "Player.app"))
		}
		// Orientation variants (🎯T100.4 / 🎯T256.2).
		switch variant {
		case "portrait":
			paths = append(paths,
				filepath.Join(cwd, "player/ios/build/xcode/Debug-"+sdkSuffix+"/PlayerPort.app"),
				filepath.Join(cwd, "player/ios/build/xcode/Release-"+sdkSuffix+"/PlayerPort.app"),
				filepath.Join(cwd, "player/ios/build/xcode/Debug-Port/PlayerPort.app"),
				filepath.Join(cwd, "player/ios/build/xcode/Debug/PlayerPort.app"),
			)
		case "landscape":
			paths = append(paths,
				filepath.Join(cwd, "player/ios/build/xcode/Debug-"+sdkSuffix+"/PlayerLand.app"),
				filepath.Join(cwd, "player/ios/build/xcode/Release-"+sdkSuffix+"/PlayerLand.app"),
				filepath.Join(cwd, "player/ios/build/xcode/Debug-Land/PlayerLand.app"),
				filepath.Join(cwd, "player/ios/build/xcode/Debug/PlayerLand.app"),
			)
		}
		paths = append(paths,
			filepath.Join(cwd, "player/ios/build/xcode/Debug-"+sdkSuffix+"/Player.app"),
			filepath.Join(cwd, "player/ios/build/xcode/Release-"+sdkSuffix+"/Player.app"),
			filepath.Join(cwd, "player/ios/build/xcode/Debug/Player.app"),
			filepath.Join(cwd, "player/ios/build/xcode/Release/Player.app"),
		)
		return paths
	case "android":
		env := os.Getenv(envPlayerAndroidPath)
		var paths []string
		if env != "" {
			paths = append(paths, env)
		}
		if libexec != "" {
			paths = append(paths, filepath.Join(libexec, "android", "player.apk"))
		}
		paths = append(paths,
			filepath.Join(cwd, "player/android/app/build/outputs/apk/debug/app-debug.apk"),
			filepath.Join(cwd, "player/android/app/build/outputs/apk/release/app-release.apk"),
		)
		return paths
	case "desktop":
		env := os.Getenv(envPlayerDesktopPath)
		var paths []string
		if env != "" {
			paths = append(paths, env)
		}
		if libexec != "" {
			paths = append(paths, filepath.Join(libexec, "desktop", "player"))
		}
		paths = append(paths,
			filepath.Join(cwd, "bin/player"),
			filepath.Join(cwd, "player/build/player"),
		)
		return paths
	default:
		return nil
	}
}

// parseListenPort extracts the TCP port from an addr like ":3030" or "127.0.0.1:3030".
func parseListenPort(addr string) int {
	if addr == "" {
		return 3030
	}
	// host:port or :port
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return 3030
	}
	p, err := strconv.Atoi(addr[i+1:])
	if err != nil || p <= 0 {
		return 3030
	}
	return p
}
