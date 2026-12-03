module github.com/marcelocantos/spyder

go 1.26.1

require (
	github.com/chromedp/chromedp v0.20.1
	github.com/coder/websocket v1.8.15
	github.com/danielpaulus/go-ios v1.0.213
	github.com/google/uuid v1.6.0
	github.com/itchyny/gojq v0.12.19
	github.com/marcelocantos/claudia v0.44.0
	github.com/marcelocantos/pigeon v0.0.0-00010101000000-000000000000
	github.com/mark3labs/mcp-go v0.47.0
	github.com/vmihailenco/msgpack/v5 v5.4.1
	go.starlark.net v0.0.0-20260613233743-8ba36ccb83fb
	golang.org/x/image v0.39.0
	golang.org/x/net v0.60.0
	gopkg.in/yaml.v3 v3.0.1
	modernc.org/sqlite v1.50.0
	software.sslmate.com/src/go-pkcs12 v0.2.0
)

require (
	github.com/arr-ai/frozen v1.11.0 // indirect
	github.com/dunglas/httpsfv v1.1.0 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/quic-go/webtransport-go v0.11.1 // indirect
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e // indirect
)

require (
	github.com/Masterminds/semver v1.5.0 // indirect
	github.com/aws/aws-sdk-go-v2 v1.43.3 // indirect
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.16 // indirect
	github.com/aws/aws-sdk-go-v2/config v1.32.34 // indirect
	github.com/aws/aws-sdk-go-v2/credentials v1.19.33 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.18.34 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.4.34 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.7.34 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.4.35 // indirect
	github.com/aws/aws-sdk-go-v2/service/bedrockruntime v1.57.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.13.34 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.5.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.33.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.38.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/sts v1.45.3 // indirect
	github.com/aws/smithy-go v1.27.6 // indirect
	github.com/cenkalti/backoff v2.2.1+incompatible // indirect
	github.com/chromedp/cdproto v0.157.8 // indirect
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/go-json-experiment/json v0.0.0-20260213210345-44df1a37e875 // indirect
	github.com/google/btree v1.1.2 // indirect
	github.com/google/jsonschema-go v0.4.2 // indirect
	github.com/grandcat/zeroconf v1.0.0 // indirect
	github.com/itchyny/timefmt-go v0.1.8 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/miekg/dns v1.1.72 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/pierrec/lz4 v2.6.1+incompatible // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/quic-go/quic-go v0.60.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/sirupsen/logrus v1.9.3 // indirect
	github.com/songgao/water v0.0.0-20200317203138-2b4b6d7c09d8 // indirect
	github.com/spf13/cast v1.7.1 // indirect
	github.com/tadglines/go-pkgs v0.0.0-20210623144937-b983b20f54f9 // indirect
	github.com/vishvananda/netlink v1.3.1 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	github.com/vmihailenco/tagparser/v2 v2.0.0 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	go.mozilla.org/pkcs7 v0.0.0-20210826202110-33d05740a352 // indirect
	golang.org/x/crypto v0.57.0 // indirect
	golang.org/x/exp v0.0.0-20230725093048-515e97ebf090 // indirect
	golang.org/x/mod v0.41.0 // indirect
	golang.org/x/sync v0.23.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	golang.org/x/time v0.5.0 // indirect
	golang.org/x/tools v0.49.0 // indirect
	golang.zx2c4.com/wintun v0.0.0-20230126152724-0fa3db229ce2 // indirect
	gvisor.dev/gvisor v0.0.0-20240405191320-0878b34101b5 // indirect
	howett.net/plist v0.0.0-20200419221736-3b63eb3a43b5 // indirect
	modernc.org/libc v1.72.0 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)

// Patched go-ios fork. Track the `spyder-patches` branch in
// marcelocantos/go-ios — a long-lived branch that rebases onto
// upstream/main periodically, carrying only the patches spyder needs
// that haven't (or shouldn't) merge upstream. Pin below to a fork SHA
// via the pseudo-version.
//
// The pin is a SHA, and rebasing spyder-patches orphans its previous
// tip: after a force-push the old SHA is unreachable from any branch,
// so GitHub may eventually GC it and `go build` of a historical spyder
// commit that pins it would fail (proxy.golang.org caches anything ever
// built, but that is not a durable guarantee). This already happened
// once — 15d4eb19 (v0.33.0-era) was orphaned by a later rebase.
//
// Fix: tag every pinned SHA in the fork so it stays permanently
// reachable. Each historical pin has a `spyder-pin-v<release>` tag
// (e.g. spyder-pin-v0.33.0, spyder-pin-v0.42.0, spyder-pin-v0.48.0).
// Rebase the branch freely; the tags keep old pins alive.
//
// When pulling in a new upstream:
//   1. cd into the fork, `git fetch upstream`,
//      `git rebase upstream/main spyder-patches`,
//      `git push --force-with-lease origin spyder-patches`.
//   2. Tag the new tip BEFORE bumping the pin, and push the tag:
//        git tag spyder-pin-v<next-spyder-release> spyder-patches
//        git push origin spyder-pin-v<next-spyder-release>
//      (or via the API, no clone needed:
//        gh api -X POST repos/marcelocantos/go-ios/git/refs \
//          -f ref=refs/tags/spyder-pin-v<next> -f sha=<new-tip-sha>)
//   3. Bump this line (`go get` refuses: the fork declares upstream's path):
//        GOWORK=off go mod edit -replace \
//          github.com/danielpaulus/go-ios=github.com/marcelocantos/go-ios@<sha>
//        GOWORK=off GOPROXY=direct go mod tidy
replace github.com/danielpaulus/go-ios => github.com/marcelocantos/go-ios v1.0.214-0.20261114225106-9ba99e489efd

// 🎯T93.2: pigeon master is unreleased; this local checkout stands in
// until a pigeon release replaces it with a version.
replace github.com/marcelocantos/pigeon => /Volumes/Storage/worktrees/pigeon-t93.2
