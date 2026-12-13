// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The rule of 🎯T315, kept in the source: every command that changes a
// device is behind CheckStage, so unattended work cannot reach it outside
// Mutate. Four rounds of review each found one more device change that
// ran after the final check; this test makes the next one a build
// failure instead of a review finding.

// adbRunners run adb. A mutating adb command passed to one directly
// (instead of to mutatingAdb) bypasses the stage rule.
var adbRunners = map[string]bool{"androidAdb": true, "androidAdbBG": true, "runCapture": true, "runCaptureCtx": true, "readAdb": true}

// simRunners run simctl.
var simRunners = map[string]bool{"runSimctl": true, "simctlQuick": true}

// iosMutatingCalls are go-ios (or local wrapper) calls that change a
// device: an install, a launch, a kill, an uninstall, a write into an
// app's container.
var iosMutatingCalls = map[string]bool{
	"zipconduit.New": true, "LaunchAppWithArgs": true, "launchViaAppservice": true, "KillProcess": true,
	"Uninstall": true, "WriteToFile": true,
}

func isMutatingLiteral(s string) bool { return isMutatingAdbArg(s) }

func callName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if x, ok := f.X.(*ast.Ident); ok && (x.Name == "zipconduit") {
			return x.Name + "." + f.Sel.Name
		}
		return f.Sel.Name
	case *ast.IndexListExpr, *ast.IndexExpr:
		return ""
	}
	return ""
}

func stringLits(n ast.Node) []string {
	var out []string
	ast.Inspect(n, func(n ast.Node) bool {
		if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING {
			if s, err := strconv.Unquote(l.Value); err == nil {
				out = append(out, s)
			}
		}
		return true
	})
	return out
}

func callsAny(n ast.Node, names ...string) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			for _, name := range names {
				if callName(c) == name {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

func TestEveryDeviceChangeIsBehindTheStageCheck(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if fn.Name.Name == "mutatingAdb" || fn.Name.Name == "readAdb" {
				continue
			}
			guarded := callsAny(fn.Body, "CheckStage", "mutatingAdb")
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := callName(c)
				pos := fset.Position(c.Pos())
				switch {
				case adbRunners[name]:
					checked++
					for _, arg := range c.Args {
						for _, s := range stringLits(arg) {
							if isMutatingLiteral(s) {
								t.Errorf("%s: %s passes the mutating adb argument %q to %s directly; use mutatingAdb, which checks the stage", pos, fn.Name.Name, s, name)
							}
						}
					}
					if c.Ellipsis.IsValid() && name != "readAdb" && name != "runCapture" && name != "runCaptureCtx" && fn.Name.Name != "androidAdbBG" {
						t.Errorf("%s: %s passes a built argument list to %s; a command built at run time may change the device, so pass it to mutatingAdb", pos, fn.Name.Name, name)
					}
				case simRunners[name]:
					checked++
					for _, arg := range c.Args {
						for _, s := range stringLits(arg) {
							if (s == "install" || s == "uninstall" || s == "launch" || s == "terminate") && !guarded {
								t.Errorf("%s: %s runs simctl %s without CheckStage", pos, fn.Name.Name, s)
							}
						}
					}
				case iosMutatingCalls[name]:
					checked++
					if !guarded {
						t.Errorf("%s: %s calls %s, which changes the device, without CheckStage", pos, fn.Name.Name, name)
					}
				}
				return true
			})
		}
	}
	if checked < 20 {
		t.Fatalf("the lint looked at only %d device commands; it is not seeing the package", checked)
	}
}
