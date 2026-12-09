// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The gate lists in CLAUDE.md and player/README.md are read from the
// files that define the gates, so a step or suite added there fails here
// until the documents name it (🎯T267, 🎯T268.3).

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// claudeTestingChapter is CLAUDE.md from "## Testing" to the next "## ".
func claudeTestingChapter(t *testing.T) string {
	t.Helper()
	const heading = "\n## Testing\n"
	text := readText(t, "CLAUDE.md")
	_, chapter, ok := strings.Cut(text, heading)
	if !ok {
		t.Fatal("CLAUDE.md has no ## Testing chapter")
	}
	chapter, _, _ = strings.Cut(chapter, "\n## ")
	return chapter
}

// A recipe line of the root check-wire target that runs a player target
// or a script.
var (
	checkWirePlayerStep = regexp.MustCompile(`^\t@?\$\(MAKE\) -C player (\S+)$`)
	checkWireScriptStep = regexp.MustCompile(`^\t@?\./(scripts/\S+)$`)
)

// rootCheckWireSteps returns what `make check-wire` runs, in order: player
// make targets and repo scripts. A recipe line of any other shape fails
// the test, so a new kind of step cannot go unlisted.
func rootCheckWireSteps(t *testing.T) []string {
	t.Helper()
	_, recipe, ok := strings.Cut(readText(t, "Makefile"), "\ncheck-wire:\n")
	if !ok {
		t.Fatal("root Makefile has no check-wire target")
	}
	var steps []string
	for _, line := range strings.Split(recipe, "\n") {
		if !strings.HasPrefix(line, "\t") {
			break
		}
		if m := checkWirePlayerStep.FindStringSubmatch(line); m != nil {
			steps = append(steps, m[1])
		} else if m := checkWireScriptStep.FindStringSubmatch(line); m != nil {
			steps = append(steps, m[1])
		} else {
			t.Fatalf("check-wire recipe line %q is neither a player target nor a script", line)
		}
	}
	if len(steps) == 0 {
		t.Fatal("root check-wire recipe is empty")
	}
	return steps
}

func TestDocsNameEveryRootCheckWireStep(t *testing.T) {
	docs := map[string]string{
		"player/README.md":            readText(t, "player/README.md"),
		"CLAUDE.md's testing chapter": claudeTestingChapter(t),
	}
	for _, step := range rootCheckWireSteps(t) {
		for name, text := range docs {
			if !strings.Contains(text, step) {
				t.Errorf("%s does not name %s, which root make check-wire runs", name, step)
			}
		}
	}
}

// A suite is recorded by one of these shell functions with a literal
// name as its first argument.
var reportSuite = regexp.MustCompile(`(?m)^\s*(?:run_suite|run_suite_skipped|record_finished|apply_classification) ([a-z][a-z0-9-]*)\b`)

func TestCLAUDETestingChapterNamesEveryReportSuite(t *testing.T) {
	seen := map[string]bool{}
	var suites []string
	for _, path := range []string{"scripts/test-report.sh", "scripts/test-report-lib.sh"} {
		for _, m := range reportSuite.FindAllStringSubmatch(readText(t, path), -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				suites = append(suites, m[1])
			}
		}
	}
	// go-unit is the suite every report has. Not finding it means the
	// pattern above no longer matches how the scripts record a suite.
	if !seen["go-unit"] {
		t.Fatalf("no go-unit suite found in the report scripts; found %v", suites)
	}
	chapter := claudeTestingChapter(t)
	for _, s := range suites {
		if !strings.Contains(chapter, "`"+s+"`") {
			t.Errorf("CLAUDE.md's testing chapter does not name the %s suite", s)
		}
	}
}
