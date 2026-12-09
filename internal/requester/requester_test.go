// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package requester

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

// fakeHost is a scripted process view.
type fakeHost struct {
	pids   []int
	err    error
	procs  map[int][2]string // pid -> {name, thread}
	client netip.AddrPort
	server netip.AddrPort
}

func (f *fakeHost) ClientPIDs(_ context.Context, client, server netip.AddrPort) ([]int, error) {
	f.client, f.server = client, server
	return f.pids, f.err
}

func (f *fakeHost) Process(pid int) (string, string) {
	p := f.procs[pid]
	return p[0], p[1]
}

// requestCtx runs a real HTTP server so the request carries a genuine
// connection, and returns the context WithRequest builds from it.
func requestCtx(t *testing.T, header string) (context.Context, netip.AddrPort, netip.AddrPort) {
	t.Helper()
	var got context.Context
	var remote, local netip.AddrPort
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = WithRequest(context.Background(), r)
		remote = netip.MustParseAddrPort(r.RemoteAddr)
		local = netip.MustParseAddrPort(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String())
	}))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest("POST", srv.URL, nil)
	if header != "" {
		req.Header.Set(Header, header)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return got, remote, local
}

func TestFromCLIUsesParentPIDAndOwnEnvironment(t *testing.T) {
	host := &fakeHost{procs: map[int][2]string{4242: {"claude", ""}}}
	env := map[string]string{ThreadEnv: "thread-abc"}
	got := FromCLI(host, 4242, func(k string) string { return env[k] })
	want := &Info{PID: 4242, T3ThreadID: "thread-abc", Name: "claude"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FromCLI = %+v, want %+v", got, want)
	}
}

func TestFromCLIUnknownIsNil(t *testing.T) {
	if got := FromCLI(&fakeHost{}, 1, func(string) string { return "" }); got != nil {
		t.Fatalf("FromCLI = %+v, want nil", got)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	in := Info{PID: 7, T3ThreadID: "t", Name: "zsh é"}
	if got := Decode(Encode(in)); got == nil || *got != in {
		t.Fatalf("Decode(Encode) = %+v", got)
	}
	for _, bad := range []string{"", "!!!", Encode(Info{})} {
		if Decode(bad) != nil {
			t.Fatalf("Decode(%q) should be nil", bad)
		}
	}
}

func TestResolveMCPPathFindsSingleClientProcess(t *testing.T) {
	ctx, remote, local := requestCtx(t, "")
	host := &fakeHost{pids: []int{99}, procs: map[int][2]string{99: {"claude", "thread-9"}}}
	got := Resolve(ctx, host)
	want := &Info{PID: 99, T3ThreadID: "thread-9", Name: "claude"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Resolve = %+v, want %+v", got, want)
	}
	if host.client != remote || host.server != local {
		t.Fatalf("looked up %v->%v, want %v->%v", host.client, host.server, remote, local)
	}
}

func TestResolveMCPPathAmbiguousAndFailureAreNil(t *testing.T) {
	ctx, _, _ := requestCtx(t, "")
	procs := map[int][2]string{1: {"a", "x"}, 2: {"b", "y"}}
	for name, host := range map[string]*fakeHost{
		"several holders": {pids: []int{1, 2}, procs: procs},
		"none":            {procs: procs},
		"lookup error":    {err: errors.New("denied"), procs: procs},
	} {
		if got := Resolve(ctx, host); got != nil {
			t.Errorf("%s: Resolve = %+v, want nil", name, got)
		}
	}
}

func TestResolveUnreadableEnvironmentOmitsThread(t *testing.T) {
	ctx, _, _ := requestCtx(t, "")
	host := &fakeHost{pids: []int{5}, procs: map[int][2]string{5: {"other", ""}}}
	got := Resolve(ctx, host)
	if want := (&Info{PID: 5, Name: "other"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("Resolve = %+v, want %+v", got, want)
	}
}

func TestResolveWithoutConnectionIsNil(t *testing.T) {
	if got := Resolve(context.Background(), &fakeHost{pids: []int{1}}); got != nil {
		t.Fatalf("Resolve = %+v, want nil", got)
	}
}

func TestResolveUsesLoopbackClaimWithoutLookup(t *testing.T) {
	claim := Info{PID: 31, T3ThreadID: "cli-thread", Name: "zsh"}
	ctx, _, _ := requestCtx(t, Encode(claim))
	host := &fakeHost{pids: []int{99}, procs: map[int][2]string{99: {"wrong", "wrong"}}}
	got := Resolve(ctx, host)
	if got == nil || *got != claim {
		t.Fatalf("Resolve = %+v, want claim %+v", got, claim)
	}
	if host.client.IsValid() {
		t.Fatal("a claimed requester must not trigger a connection lookup")
	}
}

// The system host resolves a real loopback connection to this process,
// and reads this process's own name and environment.
func TestSystemHostFindsThisProcess(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	defer func() { (<-accepted).Close() }()

	host := System()
	client := netip.MustParseAddrPort(c.LocalAddr().String())
	server := netip.MustParseAddrPort(ln.Addr().String())
	pids, err := host.ClientPIDs(context.Background(), client, server)
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 1 || pids[0] != os.Getpid() {
		t.Fatalf("ClientPIDs = %v, want [%d]", pids, os.Getpid())
	}
	// A child with a known environment: names and environments are read
	// from the kernel, as the daemon reads an MCP client's.
	// (Not /bin/sleep: the kernel hides the environment of SIP-protected
	// binaries.) The child is this test binary, parked in a helper test.
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperPark$")
	cmd.Env = append(os.Environ(), ThreadEnv+"=child-thread", "REQUESTER_PARK=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	name, thread := host.Process(cmd.Process.Pid)
	if name != filepath.Base(os.Args[0]) || thread != "child-thread" {
		t.Fatalf("Process = %q, %q", name, thread)
	}
}

// TestHelperPark is the child TestSystemHostFindsThisProcess starts.
func TestHelperPark(t *testing.T) {
	if os.Getenv("REQUESTER_PARK") == "" {
		t.Skip("helper process")
	}
	time.Sleep(time.Minute)
}

func TestParseProcArgs(t *testing.T) {
	var buf []byte
	buf = binary.LittleEndian.AppendUint32(buf, 2)
	buf = append(buf, "/usr/local/bin/claude\x00\x00\x00claude\x00--flag\x00HOME=/h\x00T3CODE_THREAD_ID=th-1\x00PATH=/bin\x00"...)
	name, env := parseProcArgs(buf, ThreadEnv)
	if name != "claude" || env != "th-1" {
		t.Fatalf("got %q %q", name, env)
	}
	if _, env := parseProcArgs(buf, "NOPE"); env != "" {
		t.Fatalf("absent env = %q", env)
	}
	if n, e := parseProcArgs([]byte{1}, ThreadEnv); n != "" || e != "" {
		t.Fatal("short buffer must yield nothing")
	}
}

// The whole MCP path with the real process view: an HTTP request from
// this process resolves back to this process.
func TestResolveRealConnectionToThisProcess(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	ctx, _, _ := requestCtx(t, "")
	got := Resolve(ctx, System())
	if got == nil || got.PID != os.Getpid() || got.Name != filepath.Base(os.Args[0]) {
		t.Fatalf("Resolve = %+v, want pid %d name %s", got, os.Getpid(), filepath.Base(os.Args[0]))
	}
}
