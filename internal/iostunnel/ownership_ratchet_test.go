// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package iostunnel

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestRatchet_TunnelOwnership names the four legal modes and checks that
// Start, Stop, AdoptOrphan, and Release never store a child and an adopted
// pid together. The child is a local shell script. Nothing here talks to
// a device, adb, a simulator, or the running daemon.
func TestRatchet_TunnelOwnership(t *testing.T) {
	cases := []struct {
		name         string
		ops          []string
		wantCmd      bool
		wantAdopted  int
		wantReleased bool
	}{
		{name: "idle", wantCmd: false, wantAdopted: 0, wantReleased: false},
		{name: "own_child", ops: []string{"start"}, wantCmd: true, wantAdopted: 0, wantReleased: false},
		{name: "own_child_then_stop", ops: []string{"start", "stop"}, wantCmd: false, wantAdopted: 0, wantReleased: false},
		{name: "adopted_orphan", ops: []string{"adopt"}, wantCmd: false, wantAdopted: 500, wantReleased: false},
		{name: "adopted_then_stop", ops: []string{"adopt", "stop"}, wantCmd: false, wantAdopted: 0, wantReleased: false},
		{name: "released", ops: []string{"adopt", "release"}, wantCmd: false, wantAdopted: 500, wantReleased: true},
		{name: "released_stop_keeps_orphan", ops: []string{"adopt", "release", "stop"}, wantCmd: false, wantAdopted: 500, wantReleased: true},
		{name: "start_then_adopt_refuses", ops: []string{"start", "adopt"}, wantCmd: true, wantAdopted: 0, wantReleased: false},
		{name: "adopt_then_start_keeps_orphan", ops: []string{"adopt", "start"}, wantCmd: false, wantAdopted: 500, wantReleased: false},
		{name: "released_child_stop_keeps_cmd", ops: []string{"start", "release", "stop"}, wantCmd: true, wantAdopted: 0, wantReleased: true},
		{name: "stop_on_idle", ops: []string{"stop"}, wantCmd: false, wantAdopted: 0, wantReleased: false},
		{name: "release_on_idle", ops: []string{"release"}, wantCmd: false, wantAdopted: 0, wantReleased: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newRatchetSupervisor(t)
			for _, op := range c.ops {
				applyTunnelOp(t, s, op)
			}
			cmd, adopted, released := tunnelFields(s)
			if cmd != c.wantCmd || adopted != c.wantAdopted || released != c.wantReleased {
				t.Fatalf("cmd=%v adopted=%d released=%v; want cmd=%v adopted=%d released=%v",
					cmd, adopted, released, c.wantCmd, c.wantAdopted, c.wantReleased)
			}
		})
	}
}

func applyTunnelOp(t *testing.T, s *Supervisor, op string) {
	t.Helper()
	var err error
	switch op {
	case "start":
		err = s.Start(context.Background())
	case "stop":
		err = s.Stop(context.Background())
	case "adopt":
		_, _ = s.AdoptOrphan()
	case "release":
		s.Release()
	default:
		t.Fatalf("unknown op %s", op)
	}
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	cmd, adopted, _ := tunnelFields(s)
	if cmd && adopted != 0 {
		t.Fatalf("after %s: cmd and adoptedPID are both set", op)
	}
}

func tunnelFields(s *Supervisor) (cmd bool, adopted int, released bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cmd != nil, s.adoptedPID, s.released
}

func newRatchetSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	script := filepath.Join(tmp, "fake-ios")
	body := []byte("#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile true; do sleep 0.2; done\n")
	if err := os.WriteFile(script, body, 0o755); err != nil {
		t.Fatal(err)
	}
	port := fakeRegistry(t)
	procs := &fakeProcs{procs: []proc{tunnelProc(500, 1)}, alive: map[int]bool{500: true}}
	installFakeProcs(t, procs)
	s := New(script, "127.0.0.1", port)
	t.Cleanup(func() {
		s.mu.Lock()
		cmd := s.cmd
		s.released = false
		s.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	return s
}

// TestRatchet_TunnelFieldCombinations records Alive for every stored
// combination of cmd, adoptedPID, and released. A dead adopted pid hides
// a live cmd: Alive does not consult cmd once adoptedPID is set.
// cmd != nil && adoptedPID != 0 is not produced by the operations above;
// the fields are set here because no Start/Stop/AdoptOrphan/Release
// sequence reaches it.
func TestRatchet_TunnelFieldCombinations(t *testing.T) {
	port := fakeRegistry(t)
	procs := &fakeProcs{alive: map[int]bool{4242: true}}
	installFakeProcs(t, procs)
	child := &exec.Cmd{Process: &os.Process{Pid: 99}}
	cases := []struct {
		name     string
		cmd      *exec.Cmd
		adopted  int
		released bool
		want     bool
	}{
		{name: "idle", want: false},
		{name: "own_child", cmd: child, want: true},
		{name: "adopted_orphan", adopted: 4242, want: true},
		{name: "both_live_adopted_pid", cmd: child, adopted: 4242, want: true},
		{name: "released_idle", released: true, want: false},
		{name: "released_child", cmd: child, released: true, want: true},
		{name: "released_orphan", adopted: 4242, released: true, want: true},
		{name: "released_both", cmd: child, adopted: 4242, released: true, want: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := New("/nonexistent/ios", "127.0.0.1", port)
			s.cmd = c.cmd
			s.adoptedPID = c.adopted
			s.released = c.released
			if got := s.Alive(); got != c.want {
				t.Fatalf("Alive=%v; want %v", got, c.want)
			}
		})
	}
	t.Run("both_dead_adopted_pid_ignores_cmd", func(t *testing.T) {
		procs.mu.Lock()
		procs.alive[4242] = false
		procs.mu.Unlock()
		s := New("/nonexistent/ios", "127.0.0.1", port)
		s.cmd = child
		s.adoptedPID = 4242
		if s.Alive() {
			t.Fatal("Alive=true; a dead adopted pid must hide the child")
		}
	})
}

// TestRatchet_TunnelSourceCounts locks the three state fields whose
// nil/set product is eight combinations. Fields above the mutex are
// configuration (binary path and probe address), not the mode.
func TestRatchet_TunnelSourceCounts(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "supervisor.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var product int
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "Supervisor" {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return false
		}
		pastMu := false
		product = 1
		for _, f := range st.Fields.List {
			fieldName := ""
			if len(f.Names) == 1 {
				fieldName = f.Names[0].Name
			}
			if fieldName == "mu" {
				pastMu = true
				continue
			}
			if !pastMu || fieldName == "" {
				continue
			}
			card := fieldCardinality(f.Type)
			if card == 0 {
				t.Fatalf("state field %s has no nil/set cardinality", fieldName)
			}
			names = append(names, fieldName)
			product *= card
		}
		return false
	})
	want := []string{"cmd", "adoptedPID", "released"}
	if len(names) != len(want) || names[0] != want[0] || names[1] != want[1] || names[2] != want[2] || product != 8 {
		t.Fatalf("tunnel state fields %v product %d; want %v product 8", names, product, want)
	}
}

func fieldCardinality(e ast.Expr) int {
	switch e.(type) {
	case *ast.StarExpr, *ast.Ident:
		// *exec.Cmd, bool, and the adopted pid are each nil-or-set.
		if id, ok := e.(*ast.Ident); ok && id.Name != "bool" && id.Name != "int" {
			return 0
		}
		return 2
	default:
		return 0
	}
}
