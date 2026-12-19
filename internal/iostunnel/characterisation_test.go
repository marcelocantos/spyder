// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package iostunnel

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/paths"
)

// Characterisation of tunnel ownership (🎯T272). The four legal modes are
// idle, own child, adopted orphan, and released. cmd and adoptedPID are
// never both set after Start, Stop, AdoptOrphan, or Release.
// registrySeen (🎯T337) is not a fifth ownership mode. It records that
// this process has seen the registry answer, so a later silence replaces
// the child instead of waiting out the startup budget. The four fields
// are a source count of sixteen combinations; a new bool, pointer, or
// pid field fails that lock until the table and the baseline move together.

const tunnelCombinationBaseline = 16

// tunnelModeFields is the source order of Supervisor's ownership fields.
// Strings, the probe port, and the mutex are payload, not modes.
var tunnelModeFields = []string{"cmd", "adoptedPID", "released", "registrySeen"}

func TestTunnelOwnershipModes(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		s := New("/nonexistent/ios", "127.0.0.1", 1)
		assertMode(t, s, false, 0, false)
		if err := s.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertNotBoth(t, s)
		if _, ok := s.AdoptOrphan(); ok {
			t.Fatal("AdoptOrphan succeeded with no registry")
		}
		assertMode(t, s, false, 0, false)
	})

	t.Run("own child", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(paths.DataDirEnv, dir)
		script := filepath.Join(dir, "fake-ios")
		body := "#!/bin/sh\ntrap 'exit 0' TERM\nwhile true; do sleep 1; done\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		port := fakeRegistry(t)
		installFakeProcs(t, &fakeProcs{
			procs: []proc{tunnelProc(500, 1)},
			alive: map[int]bool{500: true},
		})
		t.Cleanup(DisablePortClaimForTest())
		s := New(script, "127.0.0.1", port)
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Stop(context.Background()) })
		assertMode(t, s, true, 0, false)
		if _, ok := s.AdoptOrphan(); ok {
			t.Fatal("AdoptOrphan took a tunnel while this supervisor owns a child")
		}
		assertMode(t, s, true, 0, false)
		if err := s.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertMode(t, s, false, 0, false)
	})

	t.Run("adopted orphan", func(t *testing.T) {
		port := fakeRegistry(t)
		installFakeProcs(t, &fakeProcs{
			procs: []proc{tunnelProc(500, 1)},
			alive: map[int]bool{500: true},
		})
		s := New("/nonexistent/ios", "127.0.0.1", port)
		recordFor(t, s, 500, deadDaemonPID)
		pid, ok := s.AdoptOrphan()
		if !ok || pid != 500 {
			t.Fatalf("AdoptOrphan() = %d, %v; want 500, true", pid, ok)
		}
		assertMode(t, s, false, 500, false)
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start replaced a live adopted tunnel: %v", err)
		}
		assertMode(t, s, false, 500, false)
	})

	t.Run("released", func(t *testing.T) {
		port := fakeRegistry(t)
		f := &fakeProcs{
			procs: []proc{tunnelProc(500, 1)},
			alive: map[int]bool{500: true},
		}
		installFakeProcs(t, f)
		s := New("/nonexistent/ios", "127.0.0.1", port)
		recordFor(t, s, 500, deadDaemonPID)
		if _, ok := s.AdoptOrphan(); !ok {
			t.Fatal("did not adopt")
		}
		s.Release()
		assertMode(t, s, false, 500, true)
		if err := s.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		// Stop is a no-op once released, so the adopted pid stays and
		// nothing is signalled. The illegal pair stays unset.
		assertMode(t, s, false, 500, true)
		if len(f.signals) != 0 {
			t.Fatalf("Stop after Release signalled %v", f.signals)
		}
	})
}

func assertMode(t *testing.T, s *Supervisor, wantCmd bool, wantPID int, wantReleased bool) {
	t.Helper()
	s.mu.Lock()
	cmd := s.cmd != nil
	pid := s.adoptedPID
	released := s.released
	s.mu.Unlock()
	if cmd != wantCmd || pid != wantPID || released != wantReleased {
		t.Fatalf("ownership cmd=%v adoptedPID=%d released=%v; want cmd=%v adoptedPID=%d released=%v", cmd, pid, released, wantCmd, wantPID, wantReleased)
	}
	assertNotBoth(t, s)
}

func assertNotBoth(t *testing.T, s *Supervisor) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil && s.adoptedPID != 0 {
		t.Fatalf("cmd and adoptedPID both set (pid %d)", s.adoptedPID)
	}
}

func TestTunnelFieldCombinations(t *testing.T) {
	if len(tunnelModeFields) == 0 || 1<<len(tunnelModeFields) != tunnelCombinationBaseline {
		t.Fatalf("mode table %v; baseline combinations %d", tunnelModeFields, tunnelCombinationBaseline)
	}
	got := scanTunnelModeFields(t)
	if !reflect.DeepEqual(got, tunnelModeFields) {
		t.Fatalf("Supervisor mode fields are %v; the table names %v", got, tunnelModeFields)
	}
}

func scanTunnelModeFields(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "supervisor.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "Supervisor" {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				t.Fatal("Supervisor is not a struct")
			}
			var names []string
			for _, field := range st.Fields.List {
				if len(field.Names) != 1 || !isTunnelModeField(field.Names[0].Name, field.Type) {
					continue
				}
				names = append(names, field.Names[0].Name)
			}
			return names
		}
	}
	t.Fatal("Supervisor not found")
	return nil
}

// isTunnelModeField is the lens rule: a bool, a pointer (nil or set), or
// an int whose name says it is a pid. Payload strings and the mutex are
// not modes.
func isTunnelModeField(name string, typ ast.Expr) bool {
	switch x := typ.(type) {
	case *ast.StarExpr:
		return true
	case *ast.Ident:
		if x.Name == "bool" {
			return true
		}
		return x.Name == "int" && strings.Contains(name, "PID")
	default:
		return false
	}
}
