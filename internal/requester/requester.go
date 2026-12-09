// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package requester finds out who asked spyder for something (🎯T307):
// the process, its executable name and the T3 Code thread it runs in.
//
// Two paths feed it. The CLI knows its own parent process and
// environment, and passes them to the daemon in a request header. An MCP
// client is only a TCP connection to the daemon, so the daemon finds the
// process on the other end of that connection and reads its environment.
// Everything is best-effort: a field that cannot be established is left
// empty, and an unknown requester is nil.
package requester

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// ThreadEnv is the environment variable that names the T3 Code thread a
// process runs in.
const ThreadEnv = "T3CODE_THREAD_ID"

// Header carries the CLI's own account of its requester to the daemon:
// base64 of the JSON-encoded Info.
const Header = "X-Spyder-Requester"

// ResolveTimeout bounds how long finding an MCP client's process may take.
const ResolveTimeout = 2 * time.Second

// Info is who asked. Each field is omitted when unknown.
type Info struct {
	// PID is the requesting process.
	PID int `json:"pid,omitempty"`
	// T3ThreadID is the requester's T3CODE_THREAD_ID.
	T3ThreadID string `json:"t3_thread_id,omitempty"`
	// Name is the requester's executable name.
	Name string `json:"name,omitempty"`
}

// IsZero reports whether nothing is known.
func (i Info) IsZero() bool { return i == Info{} }

// Host looks at the machine's processes.
type Host interface {
	// ClientPIDs returns the processes that hold the client end of a TCP
	// connection: those with a socket whose local address is client and
	// whose peer is server.
	ClientPIDs(ctx context.Context, client, server netip.AddrPort) ([]int, error)
	// Process returns pid's executable name and T3CODE_THREAD_ID. Either
	// is empty when it cannot be read (other user, process gone).
	Process(pid int) (name, t3ThreadID string)
}

// FromCLI describes the CLI's requester: its parent process (the agent's
// shell or the agent itself), not the short-lived CLI. The thread comes
// from the CLI's own environment, which it shares with its parent.
// It returns nil when nothing is known.
func FromCLI(host Host, ppid int, getenv func(string) string) *Info {
	info := Info{T3ThreadID: getenv(ThreadEnv)}
	if ppid > 1 {
		info.PID = ppid
		info.Name, _ = host.Process(ppid)
	}
	return nilIfZero(info)
}

func nilIfZero(i Info) *Info {
	if i.IsZero() {
		return nil
	}
	return &i
}

// Encode renders info as a Header value.
func Encode(info Info) string {
	b, _ := json.Marshal(info)
	return base64.StdEncoding.EncodeToString(b)
}

// Decode parses a Header value. It returns nil for an empty or malformed one.
func Decode(v string) *Info {
	if v == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil
	}
	var info Info
	if json.Unmarshal(b, &info) != nil || info.PID < 0 {
		return nil
	}
	return nilIfZero(info)
}

type ctxKey int

const (
	connKey ctxKey = iota
	claimKey
)

type conn struct{ remote, local netip.AddrPort }

// WithRequest records, on ctx, where r came from: the connection's two
// addresses, and, when the peer is on loopback, the requester it claims
// in Header (the CLI path). A claim from a non-loopback peer is ignored,
// since a pid it names would mean nothing on this machine.
func WithRequest(ctx context.Context, r *http.Request) context.Context {
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return ctx
	}
	remote = netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port())
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if local, err := netip.ParseAddrPort(a.String()); err == nil {
			local = netip.AddrPortFrom(local.Addr().Unmap(), local.Port())
			ctx = context.WithValue(ctx, connKey, conn{remote: remote, local: local})
		}
	}
	if remote.Addr().IsLoopback() {
		if c := Decode(r.Header.Get(Header)); c != nil {
			ctx = context.WithValue(ctx, claimKey, *c)
		}
	}
	return ctx
}

// Resolve answers who is behind ctx's request, or nil. A claimed
// requester (the CLI path) is used as is. Otherwise the process on the
// other end of the connection is looked up; if none or several hold it,
// the answer is nil.
func Resolve(ctx context.Context, host Host) *Info {
	if c, ok := ctx.Value(claimKey).(Info); ok {
		return nilIfZero(c)
	}
	c, ok := ctx.Value(connKey).(conn)
	if !ok || host == nil || !c.remote.Addr().IsLoopback() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, ResolveTimeout)
	defer cancel()
	pids, err := host.ClientPIDs(ctx, c.remote, c.local)
	if err != nil || len(pids) != 1 {
		return nil
	}
	info := Info{PID: pids[0]}
	info.Name, info.T3ThreadID = host.Process(pids[0])
	return nilIfZero(info)
}
