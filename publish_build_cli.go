// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/marcelocantos/spyder/internal/devbuild"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/paths"
)

// runPublishBuild makes an Android dev build the one spyder offers to the
// running copies of that app (🎯T345). It reads the package and versionCode
// from the APK itself, so a build is only ever offered to its own package,
// and writes the store directly: whichever spyder daemon is serving offers
// it within a few seconds. The app decides whether to take it.
func runPublishBuild(args []string) {
	fs := flag.NewFlagSet("publish-build", flag.ExitOnError)
	force := fs.Bool("force", false, "publish even when the versionCode is not above the current publication")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: spyder publish-build [-force] <app.apk>")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		os.Exit(2)
	}
	apk := fs.Arg(0)
	id, err := device.ReadAPKIdentity(apk)
	if err != nil {
		fmt.Fprintf(os.Stderr, "publish-build: %v\n", err)
		os.Exit(1)
	}
	version, err := strconv.ParseInt(id.LongVersionCode, 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "publish-build: versionCode %q: %v\n", id.LongVersionCode, err)
		os.Exit(1)
	}
	store := devbuild.Store{Root: paths.AndroidDevBuildsBase()}
	b, err := store.Publish(apk, devbuild.Identity{Package: id.Package, Version: version}, *force, time.Now())
	if err != nil {
		fmt.Fprintf(os.Stderr, "publish-build: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("published %s versionCode %d (%d bytes, sha256 %s)\n", b.Package, b.Version, b.Size, b.SHA256)
}
