// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/danielpaulus/go-ios/ios/house_arrest"
)

// AppFilePuller copies a file out of an installed app's own container to a
// host path. rel is relative to the container root: Android's app data
// directory (files/…), iOS's app home (Documents/…). Used to fetch what a
// debug build writes for an oracle, such as the player's parity frame
// (ge 🎯T204.8).
type AppFilePuller interface {
	PullAppFile(id, bundleID, rel, dest string) error
}

// cleanContainerRel refuses a path that could leave the container.
func cleanContainerRel(rel string) (string, error) {
	c := path.Clean(rel)
	if rel == "" || path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("container path %q must be relative and inside the container", rel)
	}
	return c, nil
}

func writeHostFile(dest string, data []byte) error {
	// An app's own file, at a path a caller chose: private to the owner.
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0o600)
}

// PullAppFile reads the file with run-as, so the app must be debuggable
// (the player's APK is a debug build).
func (a *AndroidAdapter) PullAppFile(id, bundleID, rel, dest string) error {
	c, err := cleanContainerRel(rel)
	if err != nil {
		return err
	}
	if err := checkPackage(bundleID); err != nil {
		return err
	}
	// exec-out joins its words for the device's shell, as shell does.
	out, stderr, err := androidAdbBG("-s", id, "exec-out", "run-as", bundleID, "cat", shellWord(c))
	msg := strings.TrimSpace(string(stderr))
	// run-as reports a missing file on stdout or stderr with exit 0 on some
	// builds, so look at the text as well as the status.
	if err != nil || bytes.HasPrefix(out, []byte("cat: ")) || bytes.HasPrefix(out, []byte("run-as: ")) {
		if msg == "" {
			msg = strings.TrimSpace(string(out))
		}
		if isAndroidDeviceNotConnected(msg) {
			return fmt.Errorf("device not connected: %s", id)
		}
		return fmt.Errorf("run-as %s cat %s: %s", bundleID, c, truncate(msg, 200))
	}
	return writeHostFile(dest, out)
}

// PullAppFile reads the file over house_arrest (AFC into the app container).
func (a *IOSAdapter) PullAppFile(id, bundleID, rel, dest string) error {
	c, err := cleanContainerRel(rel)
	if err != nil {
		return err
	}
	dev, err := a.goios.Session(id)
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	afc, err := house_arrest.New(dev, bundleID)
	if err != nil {
		return fmt.Errorf("house_arrest: %w", err)
	}
	defer afc.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := afc.PullSingleFile(c, dest); err != nil {
		return fmt.Errorf("pull %s: %w", c, err)
	}
	return nil
}

// PullAppFile copies the file from the app's data container on the host.
func (a *SimulatorAdapter) PullAppFile(id, bundleID, rel, dest string) error {
	c, err := cleanContainerRel(rel)
	if err != nil {
		return err
	}
	out, err := simctlQuick("get_app_container", id, bundleID, "data")
	if err != nil {
		return fmt.Errorf("app container: %w", err)
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return errors.New("simctl returned no app container")
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(c)))
	if err != nil {
		return err
	}
	return writeHostFile(dest, data)
}
