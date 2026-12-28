.PHONY: bullseye pre-release build test test-live-session-cancel test-live-process-cancel test-report pigeon-relay-test test-integration vet fmt-check clean player player-web check-wire alert-runner permission-fixture permission-fixture-check sign release-dist release-tap release

build: bin/spyder bin/ios bin/spyder-killusbmuxd

# Run manifests record the spyder build stamp (🎯T166). Commit and dirty
# come from Go's vcs stamping; the branch only via ldflags.
STAMP_LDFLAGS = -X github.com/marcelocantos/spyder/internal/runs.BuildBranch=$(shell git rev-parse --abbrev-ref HEAD 2>/dev/null)

# Spyder player (stream glass). Self-contained C++ tree under player/;
# speaks the GE wire over spyder's relay — no link against the ge engine.
player:
	$(MAKE) -C player

# iOS system-alert runner (🎯T154): builds ios/AlertRunner for a device and
# installs it with spyder, so system_alert_tap can press SpringBoard alert
# buttons. DEVICE is the device UDID; TEAM a development team that can sign
# for it. Needs xcodegen. The dSYM stays out of the runner, because a file
# added after signing fails install verification.
alert-runner:
	@test -n "$(DEVICE)" -a -n "$(TEAM)" || { echo "usage: make alert-runner DEVICE=<udid> TEAM=<team id>"; exit 2; }
	cd ios/AlertRunner && xcodegen generate --quiet && xcodebuild build-for-testing \
		-project AlertRunner.xcodeproj -scheme AlertRunner -destination 'id=$(DEVICE)' \
		-derivedDataPath build DEVELOPMENT_TEAM=$(TEAM) DEBUG_INFORMATION_FORMAT=dwarf -allowProvisioningUpdates -quiet
	bin/spyder install $(DEVICE) $(CURDIR)/ios/AlertRunner/build/Build/Products/Debug-iphoneos/AlertHost.app
	bin/spyder install $(DEVICE) $(CURDIR)/ios/AlertRunner/build/Build/Products/Debug-iphoneos/AlertRunner-Runner.app

# Safe standalone permission fixture: distinct bundle; no Jevons/Stock Cars
# uninstall required. Run on a test device, then use system_alert to inspect
# and system_alert_tap with title_contains="local network" to answer.
permission-fixture:
	@test -n "$(DEVICE)" -a -n "$(TEAM)" || { echo "usage: make permission-fixture DEVICE=<udid> TEAM=<team id>"; exit 2; }
	cd ios/PermissionFixture && xcodegen generate --quiet && xcodebuild build \
		-project PermissionFixture.xcodeproj -scheme PermissionFixture -destination 'id=$(DEVICE)' \
		-derivedDataPath build DEVELOPMENT_TEAM=$(TEAM) DEBUG_INFORMATION_FORMAT=dwarf -allowProvisioningUpdates -quiet
	bin/spyder install $(DEVICE) $(CURDIR)/ios/PermissionFixture/build/Build/Products/Debug-iphoneos/PermissionFixture.app

# Compile the disposable fixture without credentials; this is not a live
# physical-device oracle. For that use permission-fixture with a signing team.
permission-fixture-check:
	cd ios/PermissionFixture && xcodegen generate --quiet && xcodebuild build \
		-project PermissionFixture.xcodeproj -scheme PermissionFixture \
		-destination 'generic/platform=iOS Simulator' -derivedDataPath build CODE_SIGNING_ALLOWED=NO -quiet

# Browser player (🎯T101/🎯T106): same tree compiled to wasm; the daemon
# serves player/web/dist at /player/.
player-web:
	$(MAKE) -C player web

# Player wire layout oracle (macOS/C++ only — see ENT-006 / 🎯T132.6),
# the glass's perf attribution oracle (ge 🎯T220, 🎯T285), its audio playout
# schedule (ge 🎯T218), and the pigeon
# fragment vector shared with the Go framer (🎯T265).
check-wire:
	$(MAKE) -C player check-wire
	$(MAKE) -C player check-blobstore
	$(MAKE) -C player check-replay
	$(MAKE) -C player check-perf
	$(MAKE) -C player check-audio-playout
	$(MAKE) -C player check-pigeon-framing
	$(MAKE) -C player check-sigpipe
	$(MAKE) -C player check-ios-variants
	@./scripts/check-wire-ge.sh

# Parent ../go.work (claudia/jevons) does not list this module; force
# module mode so vet/test/build work from a sibling checkout.
GOWORK ?= off
export GOWORK

# Studio secrets (🎯T133) need Security.framework via cgo. Default on
# darwin is CGO_ENABLED=1 when a cgo file is selected; force it so a
# parent shell with CGO_ENABLED=0 cannot silently drop SecItem*.
bin/spyder: $(shell find . -name '*.go' -not -path './bin/*' -not -path './cmd/*' 2>/dev/null) go.mod go.sum internal/dashboard/index.html internal/dashboard/app.js internal/dashboard/move.js
	@mkdir -p bin
	@set -eu; \
	tmp=$$(mktemp bin/.spyder.build.XXXXXX); \
	trap 'rm -f "$$tmp"' EXIT; \
	PKG_CONFIG_PATH="$$(./scripts/sodium-pkgconfig.sh)" CGO_ENABLED=1 go build -ldflags "-X main.version=dev $(STAMP_LDFLAGS)" -o "$$tmp" . && \
	./scripts/atomic-install.sh "$$tmp" bin/spyder

# sign builds each binary into a staging directory, signs all of them, and
# only then publishes. A signer failure leaves the existing binaries in place
# (🎯T133.1). Required before secret import / fastlane.
sign:
	@set -eu; \
	mkdir -p bin; \
	stage=$$(mktemp -d "$(CURDIR)/bin/.sign.XXXXXX"); \
	trap 'rm -rf "$$stage"' EXIT; \
	PKG_CONFIG_PATH="$$(./scripts/sodium-pkgconfig.sh)" CGO_ENABLED=1 go build -ldflags "-X main.version=dev $(STAMP_LDFLAGS)" -o "$$stage/spyder" .; \
	go build -mod=mod -o "$$stage/ios" github.com/danielpaulus/go-ios; \
	go build -o "$$stage/spyder-killusbmuxd" ./cmd/spyder-killusbmuxd; \
	if [ -f "$(CURDIR)/bin/player" ]; then cp -p "$(CURDIR)/bin/player" "$$stage/player"; fi; \
	SPYDER_SIGNING_STAGE=1 SPYDER_SIGN_ID=com.marcelocantos.spyder ./scripts/codesign-spyder.sh "$$stage/spyder"; \
	SPYDER_SIGNING_STAGE=1 SPYDER_SIGN_ID=com.marcelocantos.spyder.ios ./scripts/codesign-spyder.sh "$$stage/ios"; \
	SPYDER_SIGNING_STAGE=1 SPYDER_SIGN_ID=com.marcelocantos.spyder.killusbmuxd ./scripts/codesign-spyder.sh "$$stage/spyder-killusbmuxd"; \
	if [ -f "$$stage/player" ]; then SPYDER_SIGNING_STAGE=1 SPYDER_SIGN_ID=com.marcelocantos.spyder.player ./scripts/codesign-spyder.sh "$$stage/player"; fi; \
	./scripts/atomic-install.sh "$$stage/spyder" "$(CURDIR)/bin/spyder"; \
	./scripts/atomic-install.sh "$$stage/ios" "$(CURDIR)/bin/ios"; \
	./scripts/atomic-install.sh "$$stage/spyder-killusbmuxd" "$(CURDIR)/bin/spyder-killusbmuxd"; \
	if [ -f "$$stage/player" ]; then ./scripts/atomic-install.sh "$$stage/player" "$(CURDIR)/bin/player"; fi

# bin/spyder-killusbmuxd is a single-purpose helper for the doctor's
# --fix path. It runs `killall usbmuxd` and exits. Built as a
# separate binary so the operator can grant it NOPASSWD sudo via a
# sudoers.d entry without giving the main spyder binary any
# privilege. See cmd/spyder-killusbmuxd/main.go for sudoers setup.
bin/spyder-killusbmuxd: cmd/spyder-killusbmuxd/main.go
	@mkdir -p bin
	@set -eu; \
	tmp=$$(mktemp bin/.spyder-killusbmuxd.build.XXXXXX); \
	trap 'rm -f "$$tmp"' EXIT; \
	go build -o "$$tmp" ./cmd/spyder-killusbmuxd && \
	./scripts/atomic-install.sh "$$tmp" bin/spyder-killusbmuxd

# bin/ios is the bundled go-ios CLI / tunnel daemon. spyder spawns
# `ios tunnel start --userspace` as a subprocess for iOS-17+ RSD
# device discovery. The binary is built from the same go-ios module
# version pinned in go.mod (with the local `replace` during the
# upstream PR shake-out).
#
# `-mod=mod` is required because go-ios's CLI pulls in deps (docopt,
# gopacket, struc, ...) that spyder itself doesn't import — `go mod
# tidy` strips them from go.sum, but the ios build needs them. mod
# mode auto-fetches them at build time.
#
# Depends on go.mod/go.sum so bumping the go-ios pin (the `replace`
# target SHA) rebuilds the bundled binary — otherwise the file target
# is considered up-to-date and `make build` silently ships the old ios.
bin/ios: go.mod go.sum
	@mkdir -p bin
	@set -eu; \
	tmp=$$(mktemp bin/.ios.build.XXXXXX); \
	trap 'rm -f "$$tmp"' EXIT; \
	go build -mod=mod -o "$$tmp" github.com/danielpaulus/go-ios && \
	./scripts/atomic-install.sh "$$tmp" bin/ios

# Patched go-ios packages whose own tests guard spyder against a
# regression in the pinned fork (🎯T195: browseApps on a dead connection).
GOIOS_GUARD_PKGS := github.com/danielpaulus/go-ios/ios/installationproxy

test:
	CGO_ENABLED=1 env -u SPYDER_LIVE_WIFI_SERIAL -u SPYDER_LIVE_WIFI_APK -u SPYDER_LIVE_WIFI_RECONNECT go test ./... $(GOIOS_GUARD_PKGS)
	@if [ "$(shell uname -s)" = Darwin ]; then $(MAKE) check-wire; fi
	@$(MAKE) pigeon-relay-test

# 🎯T93.2: the pigeon backend (pairing, catalogue, fragmented wire) against
# the real pigeon relay binary, built from the pigeon module spyder links.
pigeon-relay-test:
	@mkdir -p bin
	@set -eu; \
	tmp=$$(mktemp "$(CURDIR)/bin/.pigeon-relay.build.XXXXXX"); \
	trap 'rm -f "$$tmp"' EXIT; \
	cd "$$(go list -m -f '{{.Dir}}' github.com/marcelocantos/pigeon)" && \
	  GOWORK=off CGO_ENABLED=1 go build -o "$$tmp" ./cmd/pigeon && \
	  "$(CURDIR)/scripts/atomic-install.sh" "$$tmp" "$(CURDIR)/bin/pigeon-relay"
	SPYDER_PIGEON_RELAY_BIN="$(CURDIR)/bin/pigeon-relay" CGO_ENABLED=1 \
	  go test -count=1 -run '^TestAgainstRelayBinary$$' ./internal/pigeonback

vet:
	CGO_ENABLED=1 go vet ./...

fmt-check:
	@test -z "$$(gofmt -l .)" || (gofmt -l .; exit 1)

# test-report runs every tier on a clean-tree HEAD and writes
# TEST-REPORT.json. The report is committed (amended into the code commit
# it vouches for) and is the CI/hook evidence that tests were actually
# run. See 🎯T26.4.
test-report:
	@./scripts/test-report.sh

# test-integration is reserved for HIL / integration tests that
# require real devices or external services. Currently a no-op stub —
# HIL coverage runs through the SPYDER_LIVE_UDID-gated _Live tests.
test-integration:
	@echo "no integration tier configured; HIL tests run via SPYDER_LIVE_UDID-gated _Live tests"

bullseye:
	@test -z "$$(gofmt -l .)" && echo "✓ fmt" || \
	 (echo "✗ gofmt issues:"; gofmt -l .; exit 1)
	@CGO_ENABLED=1 go vet ./... && echo "✓ vet"
	@set -eu; \
	mkdir -p bin; \
	tmp=$$(mktemp bin/.spyder.build.XXXXXX); \
	trap 'rm -f "$$tmp"' EXIT; \
	CGO_ENABLED=1 go build -ldflags "-X main.version=dev $(STAMP_LDFLAGS)" -o "$$tmp" . && \
	./scripts/atomic-install.sh "$$tmp" bin/spyder && echo "✓ build"
	@set -eu; \
	mkdir -p bin; \
	tmp=$$(mktemp bin/.ios.build.XXXXXX); \
	trap 'rm -f "$$tmp"' EXIT; \
	go build -mod=mod -o "$$tmp" github.com/danielpaulus/go-ios && \
	./scripts/atomic-install.sh "$$tmp" bin/ios && echo "✓ build ios"
	@CGO_ENABLED=1 env -u SPYDER_LIVE_WIFI_SERIAL -u SPYDER_LIVE_WIFI_APK -u SPYDER_LIVE_WIFI_RECONNECT go test ./... $(GOIOS_GUARD_PKGS) && echo "✓ tests"
	@if [ "$(shell uname -s)" = Darwin ]; then $(MAKE) check-wire && echo "✓ check-wire"; fi
	@$(MAKE) -s pigeon-relay-test >/dev/null && echo "✓ pigeon relay"
	@dirty=$$(git status --porcelain | grep -vE 'bullseye\.yaml$$' || true); \
	if [ -z "$$dirty" ]; then echo "✓ working tree clean"; \
	else \
	  echo ""; \
	  echo "================================================================"; \
	  echo "⚠  DIRTY WORKING TREE"; \
	  echo ""; \
	  echo "Warning only — invariants still pass (exit 0)."; \
	  echo "Look at the files below before starting a new target."; \
	  echo "Leftover work from a different objective → park it in a commit first."; \
	  echo "This session's WIP on the recommended target → continue."; \
	  echo "================================================================"; \
	  echo "$$dirty"; \
	  echo "================================================================"; \
	  echo ""; \
	fi

pre-release: bullseye
	@./scripts/check-test-report-fresh.sh && echo "✓ test-report fresh"

# Local release (🎯T135). VERSION is required for package:
#   VERSION=0.86.0 make release-dist
#   VERSION=0.86.0 make release
# release-tap may omit VERSION when dist/ already holds the tarball.
release-dist:
	./scripts/release-package.sh $(VERSION)

release-tap:
	./scripts/release-tap.sh $(VERSION)

release: pre-release release-dist
	./scripts/release-publish.sh $(VERSION)

clean:
	rm -rf bin/
	$(MAKE) -C player clean

# Explicit local whole-daemon cancellation gate, using only disposable desktop
# processes. A supplied tree binary and an unused loopback port are required.
test-live-session-cancel:
	@test -x "$(SPYDER_LIVE_BINARY)" || { echo "set SPYDER_LIVE_BINARY to a built tree binary"; exit 2; }
	SPYDER_LIVE_BINARY="$(SPYDER_LIVE_BINARY)" go test -v ./internal/daemon -run '^TestEnsureSessionCancellationDesktop_Live$$' -count=1

# Read-only hardware-bound cancellation gate: reserve the selected iOS device
# first. It forwards a real process-list request, holds its response, cancels
# the owned channel, and verifies a fresh query. No apps are launched/stopped.
test-live-process-cancel:
	@test -n "$(SPYDER_LIVE_UDID)" || { echo "set SPYDER_LIVE_UDID to the reserved canonical iOS hardware UDID"; exit 2; }
	SPYDER_LIVE_UDID="$(SPYDER_LIVE_UDID)" SPYDER_LIVE_PROCESS_CANCEL=1 go test -v ./internal/device -run '^TestIOSAcquiredProcessReadCancellation_Live$$' -count=1 -timeout 90s

# Read-only shipped CLI/daemon/provider -> live T3 webhook journey. The callback
# credential is read from a scratch file; no URL appears in process arguments.
.PHONY: test-live-notify
test-live-notify:
	@test -x "$(SPYDER_LIVE_BINARY)" -a -n "$(SPYDER_NOTIFY_DEVICE_ID)" -a -n "$(SPYDER_NOTIFY_PLATFORM)" -a -f "$(SPYDER_NOTIFY_WEBHOOK_FILE)" || { echo "Set SPYDER_LIVE_BINARY, SPYDER_NOTIFY_DEVICE_ID, SPYDER_NOTIFY_PLATFORM and SPYDER_NOTIFY_WEBHOOK_FILE (scratch file)"; exit 2; }
	SPYDER_NOTIFY_LIVE=1 go test -v ./internal/daemon -run '^TestDeviceNotification_Live$$' -count=1 -timeout 45s

# Generic recurring subscription: two real shell verification runs -> live T3.
.PHONY: test-live-events
test-live-events:
	@test -x "$(SPYDER_LIVE_BINARY)" -a -f "$(SPYDER_NOTIFY_WEBHOOK_FILE)" || { echo "Set SPYDER_LIVE_BINARY and SPYDER_NOTIFY_WEBHOOK_FILE (scratch file)"; exit 2; }
	SPYDER_NOTIFY_LIVE=1 SPYDER_NOTIFY_EVENT_LIVE=1 go test -v ./internal/daemon -run '^TestDeviceNotification_Live$$' -count=1 -timeout 45s

.PHONY: test-live-device-events
test-live-device-events:
	@test -x "$(SPYDER_LIVE_BINARY)" -a -n "$(SPYDER_NOTIFY_DEVICE_ID)" -a -n "$(SPYDER_NOTIFY_PLATFORM)" -a -f "$(SPYDER_NOTIFY_WEBHOOK_FILE)" || { echo "Set tree binary, device hardware ID, platform and scratch webhook file"; exit 2; }
	SPYDER_NOTIFY_LIVE=1 SPYDER_NOTIFY_DEVICE_EVENT_LIVE=1 go test -v ./internal/daemon -run '^TestDeviceNotification_Live$$' -count=1 -timeout 45s

# Attended hardware journey against an isolated tree-built daemon on :3131.
# Ignore its first prompt; replug/approve only when the test prints REPLUG.
.PHONY: test-live-agent-reconnect
test-live-agent-reconnect:
	@test -n "$(SPYDER_LIVE_UDID)" -a -n "$(SPYDER_AGENT_RECONNECT_LOG)" || { echo "set SPYDER_LIVE_UDID and SPYDER_AGENT_RECONNECT_LOG for the isolated :3131 daemon"; exit 2; }
	SPYDER_AGENT_RECONNECT_LIVE=1 SPYDER_LIVE_UDID="$(SPYDER_LIVE_UDID)" SPYDER_AGENT_RECONNECT_LOG="$(SPYDER_AGENT_RECONNECT_LOG)" go test -v ./internal/daemon -run '^TestAgentReconnectAfterMissedPrompt_Live$$' -count=1 -timeout 11m

# Real codec migration and HTTP/startup-retention journey (T178).
# The journey requires an existing empty scratch dir and real screenshot paths.
ARCHIVE_PYTHON ?= $(HOME)/.py/bin/python
.PHONY: test-archive-migration test-live-runs-archive
test-archive-migration:
	PYTHONDONTWRITEBYTECODE=1 $(ARCHIVE_PYTHON) -m unittest discover -s scripts -p test_recompress_run_archives.py -v

test-live-runs-archive:
	@test -n "$(SPYDER_LIVE_RUNS_ARCHIVE_DIR)" -a -n "$(SPYDER_LIVE_RUNS_ARCHIVE_PNGS)" || { echo "Set SPYDER_LIVE_RUNS_ARCHIVE_DIR (empty scratch) and SPYDER_LIVE_RUNS_ARCHIVE_PNGS (colon-separated)"; exit 2; }
	go test ./internal/daemon -run '^TestRunsArchive_Live$$' -count=1 -v

# Run in the lab pool, with a paired ASUS. The test starts its own daemon.
.PHONY: test-wireless-standing
test-wireless-standing: build
	@test -n "$$SPYDER_LIVE_WIFI_SERIAL" || (echo 'Set SPYDER_LIVE_WIFI_SERIAL (reserved lab S24 or ASUS)'; exit 1)
	go test -v -count=1 -timeout 10m -run '^TestWirelessStandingOrder_Live$$' ./internal/daemon -args -spyder-live-wifi

.PHONY: test-wireless
test-wireless: build
	@test -n "$$SPYDER_LIVE_WIFI_SERIAL" || (echo 'Set SPYDER_LIVE_WIFI_SERIAL to the lab ASUS serial'; exit 1)
	go test -v -count=1 -run '^TestWirelessAlias_Live$$' ./internal/daemon -args -spyder-live-wifi

.PHONY: test-installed-version
test-installed-version: bin/spyder
	go test -v -count=1 -timeout 6m -run '^TestInstalledVersion_Live$$' ./internal/daemon -args -spyder-live-installed

# Run in the lab pool. See TestIOSInstallBeforeLaunch_Live for fixture details.
.PHONY: test-ios-core-install
test-ios-core-install:
	@test -n "$$SPYDER_TEST_IOS_FIXTURE" || (echo "Set SPYDER_TEST_IOS_FIXTURE to the signed fixture directory"; exit 1)
	SPYDER_LIVE_CORE_FIXTURE="$$SPYDER_TEST_IOS_FIXTURE" go test -v -count=1 -timeout 2m ./internal/device -run '^TestCoreDeviceInstall_Live$$'

.PHONY: test-ios-install-before-launch
test-ios-install-before-launch: bin/spyder
	@test -n "$$SPYDER_TEST_IOS_FIXTURE" || (echo 'Set SPYDER_TEST_IOS_FIXTURE to the directory holding signed 1.app, 2.app and 3.app'; exit 1)
	SPYDER_LIVE_IOS_FIXTURE="$$SPYDER_TEST_IOS_FIXTURE" go test -v -count=1 -timeout 3m -run '^TestIOSInstallBeforeLaunch_Live$$' ./internal/daemon -args -spyder-live-ios-install
