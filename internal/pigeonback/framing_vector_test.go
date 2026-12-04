// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestFramingVector is the shared fragment-byte vector. The Go framer
// and player/tools/check-pigeon-framing (which compiles the C++ framer
// PigeonLink.cpp uses) both have to produce these bytes. A flag bit or
// a length that moves on only one side fails that side's check.
func TestFramingVector(t *testing.T) {
	text, err := os.ReadFile("testdata/framing.vector")
	if err != nil {
		t.Fatal(err)
	}
	var cases int
	for _, line := range strings.Split(string(text), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "flag=") {
			if line != "flag=01" || FlagFinal != 0x01 {
				t.Fatalf("flag line %q, FlagFinal=%#x", line, FlagFinal)
			}
			continue
		}
		if strings.HasPrefix(line, "max_message=") {
			if line != "max_message=16777216" || MaxWireMessage != 16<<20 {
				t.Fatalf("cap line %q, MaxWireMessage=%d", line, MaxWireMessage)
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("bad vector line %q", line)
		}
		maxPayload, err := strconv.Atoi(fields[0])
		if err != nil {
			t.Fatal(err)
		}
		var msg []byte
		if fields[1] != "-" {
			msg, err = hex.DecodeString(fields[1])
			if err != nil {
				t.Fatal(err)
			}
		}
		var want [][]byte
		for _, part := range strings.Split(fields[2], ",") {
			frag, err := hex.DecodeString(part)
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, frag)
		}
		var got [][]byte
		if err := SendFragmented(func(b []byte) error {
			got = append(got, append([]byte(nil), b...))
			return nil
		}, msg, maxPayload); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("%q: %d fragments, want %d", line, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("%q frag %d\n got %x\nwant %x", line, i, got[i], want[i])
			}
		}
		n := 0
		back, err := RecvFragmented(context.Background(), func(context.Context) ([]byte, error) {
			n++
			return got[n-1], nil
		})
		if err != nil || !bytes.Equal(back, msg) {
			t.Fatalf("%q round trip %x err %v", line, back, err)
		}
		cases++
	}
	if cases < 1 {
		t.Fatal("vector has no cases")
	}

	tool := filepath.Join(t.TempDir(), "check-pigeon-framing")
	cmd := exec.Command("clang++", "-std=c++20", "-I", repoPlayerInclude(t),
		filepath.Join(repoRoot(t), "player/tools/check-pigeon-framing.cpp"),
		"-o", tool)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile C++ framer: %v\n%s", err, out)
	}
	vector, err := filepath.Abs("testdata/framing.vector")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(tool, vector).CombinedOutput(); err != nil {
		t.Fatalf("C++ framer diverged: %v\n%s", err, out)
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(dir, "..", ".."))
}

func repoPlayerInclude(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "player/include")
}
