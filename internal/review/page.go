// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// A web probe reads a page that anybody could read. The checks file names the
// address and a server may redirect it, so neither is trusted with this Mac
// or its network. The address is held to publicPage on the first request and
// on every redirect, and the connection to publicAddr on the IP it is about to
// be made to, after the name has been resolved: a name cannot stand in for a
// private address.

// publicPage says a web probe may ask for u.
func publicPage(u *url.URL) error {
	host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	under := func(name string) bool { return host == name || strings.HasSuffix(host, "."+name) }
	ip, err := netip.ParseAddr(host)
	if u.Scheme != "https" || host == "" || under("localhost") || under("local") || err == nil && !publicAddr(ip) {
		return fmt.Errorf("%s is not a public https page", quoted(u.String()))
	}
	return nil
}

// notPublic is what netip calls global unicast and not private, and is still
// not the public internet: "this network", a carrier's or a tailnet's shared
// addresses, and ranges set aside.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("fec0::/10"),
}

// nat64 carries an IPv4 address in its last four bytes, and is what a network
// with only IPv6 gives for a public one.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// publicAddr says a is an address on the public internet: not this Mac's
// (loopback, unspecified), not its network's (private, link-local,
// multicast), not one of notPublic.
func publicAddr(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if nat64.Contains(a) {
		b := a.As16()
		a = netip.AddrFrom4([4]byte(b[12:]))
	}
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// publicOnly refuses a connection to an address that is not public. The dialer
// calls it with the IP it is about to connect to.
func publicOnly(_, address string, _ syscall.RawConn) error {
	to, err := netip.ParseAddrPort(address)
	if err != nil || !publicAddr(to.Addr()) {
		return fmt.Errorf("%s is not a public address", quoted(address))
	}
	return nil
}

// pageTransport connects to public addresses and nothing else. It uses no
// proxy: a proxy resolves the name where this cannot see.
var pageTransport = &http.Transport{
	DialContext:         (&net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}).DialContext,
	ForceAttemptHTTP2:   true,
	TLSHandshakeTimeout: 10 * time.Second,
	IdleConnTimeout:     30 * time.Second,
}

// pageClient reads web pages for the probes.
func pageClient() *http.Client {
	return &http.Client{Timeout: pageWait, Transport: pageTransport, CheckRedirect: publicRedirect}
}

// publicRedirect holds a redirect to what the first request was held to.
func publicRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if err := publicPage(req.URL); err != nil {
		return fmt.Errorf("redirected: %w", err)
	}
	return nil
}

var (
	hiddenRE = regexp.MustCompile(`(?is)<(script|style|head)\b.*?</(script|style|head)>|<!--.*?-->`)
	tagRE    = regexp.MustCompile(`(?s)<[^>]*>`)
	spaceRE  = regexp.MustCompile(`\s+`)
)

// readPage is a page's status and the words on it.
func (m *machine) readPage(ctx context.Context, address string) (any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if err := publicPage(req.URL); err != nil {
		return nil, err
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFact))
	if err != nil {
		return nil, err
	}
	text := tagRE.ReplaceAllString(hiddenRE.ReplaceAllString(string(raw), " "), " ")
	text = strings.TrimSpace(spaceRE.ReplaceAllString(html.UnescapeString(text), " "))
	return map[string]any{"status": resp.StatusCode, "text": text}, nil
}
