// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/simlease"
)

// connHost is a fake connection-to-process resolver.
type connHost struct {
	pids  []int
	procs map[int][2]string
}

func (h connHost) ClientPIDs(context.Context, netip.AddrPort, netip.AddrPort) ([]int, error) {
	return h.pids, nil
}
func (h connHost) Process(pid int) (string, string) { return h.procs[pid][0], h.procs[pid][1] }

// requestContext is the context the daemon builds for a request arriving
// over a real loopback connection, optionally carrying the CLI's header.
func requestContext(t *testing.T, header string) context.Context {
	t.Helper()
	var ctx context.Context
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = requester.WithRequest(context.Background(), r)
	}))
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL, nil)
	if header != "" {
		req.Header.Set(requester.Header, header)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return ctx
}

func leaseHandler(t *testing.T, host requester.Host) *Handler {
	t.Helper()
	h := newHandlerWithStubs(t, &stubAdapter{}, nil)
	now := time.Unix(1_800_000_000, 0)
	m, err := simlease.New(&simlease.Args{Simctl: &leaseSimctl{state: "Shutdown"}, Now: func() time.Time { return now },
		PIDAlive: func(int) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	h.SetSimLeases(m)
	h.bootedSims = func(context.Context) ([]device.Info, error) { return nil, nil }
	h.SetRequesterHost(host)
	return h
}

func acquireAndList(t *testing.T, h *Handler, ctx context.Context) (acquired, listed string) {
	t.Helper()
	res, err := h.Dispatch(ctx, "sim_acquire", map[string]any{
		"device_type": leaseTestType, "runtime": leaseTestRuntime, "owner": "agent",
	})
	if err != nil || res.IsError {
		t.Fatalf("sim_acquire: %v %s", err, leaseText(res))
	}
	acquired = leaseText(res)
	res, err = h.Dispatch(context.Background(), "sim_leases", nil)
	if err != nil || res.IsError {
		t.Fatalf("sim_leases: %v %s", err, leaseText(res))
	}
	return acquired, leaseText(res)
}

func leaseRow(t *testing.T, listed string) map[string]any {
	t.Helper()
	var st struct {
		Leases []map[string]any `json:"leases"`
	}
	if err := json.Unmarshal([]byte(listed), &st); err != nil || len(st.Leases) != 1 {
		t.Fatalf("sim_leases = %s (%v)", listed, err)
	}
	return st.Leases[0]
}

// MCP path: the process on the other end of the connection is recorded.
func TestSimAcquireRecordsMCPClientProcess(t *testing.T) {
	h := leaseHandler(t, connHost{pids: []int{4242}, procs: map[int][2]string{4242: {"claude", "thread-xyz"}}})
	_, listed := acquireAndList(t, h, requestContext(t, ""))
	row := leaseRow(t, listed)
	wantRequester(t, row, 4242, "thread-xyz", "claude")
	t.Logf("sim_leases row: %s", mustJSON(t, row))
}

// MCP path, several processes share the connection: record none.
func TestSimAcquireAmbiguousMCPClientRecordsNothing(t *testing.T) {
	h := leaseHandler(t, connHost{pids: []int{10, 11}, procs: map[int][2]string{10: {"a", "t"}, 11: {"b", "t"}}})
	_, listed := acquireAndList(t, h, requestContext(t, ""))
	if _, ok := leaseRow(t, listed)["requester"]; ok {
		t.Fatalf("requester present for an ambiguous connection: %s", listed)
	}
}

// CLI path: the CLI's own account (parent pid, environment) is recorded,
// with no connection lookup.
func TestSimAcquireRecordsCLIRequester(t *testing.T) {
	h := leaseHandler(t, connHost{pids: []int{999}, procs: map[int][2]string{999: {"wrong", "wrong"}}})
	hdr := requester.Encode(requester.Info{PID: 31, T3ThreadID: "cli-thread", Name: "zsh"})
	_, listed := acquireAndList(t, h, requestContext(t, hdr))
	wantRequester(t, leaseRow(t, listed), 31, "cli-thread", "zsh")
}

// No connection information at all (an in-process call): omitted.
func TestSimAcquireWithoutConnectionOmitsRequester(t *testing.T) {
	h := leaseHandler(t, connHost{pids: []int{1}})
	_, listed := acquireAndList(t, h, context.Background())
	if strings.Contains(listed, "requester") {
		t.Fatalf("unexpected requester: %s", listed)
	}
}

func wantRequester(t *testing.T, row map[string]any, pid float64, thread, name string) {
	t.Helper()
	r, _ := row["requester"].(map[string]any)
	if len(r) != 3 || r["pid"] != pid || r["t3_thread_id"] != thread || r["name"] != name {
		t.Fatalf("requester = %v, want pid %v thread %q name %q", r, pid, thread, name)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// emu_boot records a descriptive row with avd, pid and requester;
// emu_shutdown removes it. No real emulator is started or stopped.
func TestEmuBootRecordsAndShutdownRemoves(t *testing.T) {
	h := leaseHandler(t, connHost{pids: []int{4242}, procs: map[int][2]string{4242: {"claude", "thread-xyz"}}})
	var booted, killed []string
	h.emu = &emuFuncs{
		boot: func(name string) (string, int, error) {
			booted = append(booted, name)
			return name + " started", 600, nil
		},
		avdName:  func(serial string) string { return "spyder_fold" },
		shutdown: func(serial string) error { killed = append(killed, serial); return nil },
	}
	// Dead-pid sweeping is exercised in simlease tests; here the launcher is "alive".
	res, err := h.Dispatch(requestContext(t, ""), "emu_boot", map[string]any{"name": "spyder_fold", "owner": "agent"})
	if err != nil || res.IsError {
		t.Fatalf("emu_boot: %v %s", err, leaseText(res))
	}
	if len(booted) != 1 || booted[0] != "spyder_fold" {
		t.Fatalf("booted = %v", booted)
	}
	res, _ = h.Dispatch(context.Background(), "sim_leases", nil)
	var st struct {
		Leases []map[string]any `json:"leases"`
	}
	_ = json.Unmarshal([]byte(leaseText(res)), &st)
	if len(st.Leases) != 1 {
		t.Fatalf("sim_leases = %s", leaseText(res))
	}
	row := st.Leases[0]
	wantRequester(t, row, 4242, "thread-xyz", "claude")
	if row["avd"] != "spyder_fold" || row["pid"] != float64(600) || row["name"] != "spyder_fold" ||
		row["owner"] != "agent" || row["action"] != "booted" || row["descriptive"] != true {
		t.Fatalf("row = %v", row)
	}
	t.Logf("android sim_leases row: %s", mustJSON(t, row))

	if res, err := h.Dispatch(context.Background(), "emu_shutdown", map[string]any{"serial": "emulator-5554"}); err != nil || res.IsError {
		t.Fatalf("emu_shutdown: %v %s", err, leaseText(res))
	}
	if len(killed) != 1 {
		t.Fatalf("killed = %v", killed)
	}
	res, _ = h.Dispatch(context.Background(), "sim_leases", nil)
	st.Leases = nil
	_ = json.Unmarshal([]byte(leaseText(res)), &st)
	if len(st.Leases) != 0 {
		t.Fatalf("record survived emu_shutdown: %s", leaseText(res))
	}
}
