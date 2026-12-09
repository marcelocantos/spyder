// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

// testdata/pigeon-framing.txt is the fragment vector shared with
// player/tools/check-pigeon-framing, which compiles the C++ framer.

type framingCase struct {
	name string
	// recvOnly cases are fed to the receiver only. The sender is not
	// asked to produce their fragments, so they have no max line.
	recvOnly bool
	max      int
	msg      []byte
	frag     [][]byte
}

type framingVector struct {
	flagFinal   int
	maxFragment int
	maxMessage  int
	sawFlag     bool
	sawFragment bool
	sawMessage  bool
	cases       []framingCase
}

func loadFramingVector(t *testing.T) framingVector {
	t.Helper()
	raw, err := os.ReadFile("testdata/pigeon-framing.txt")
	if err != nil {
		t.Fatal(err)
	}
	v, err := parseFramingVector(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func parseFramingVector(text string) (framingVector, error) {
	var v framingVector
	var cur *framingCase
	finish := func() error {
		if cur == nil {
			return nil
		}
		if cur.msg == nil || len(cur.frag) == 0 || (cur.max < 0) != cur.recvOnly {
			return fmt.Errorf("case %q is incomplete", cur.name)
		}
		for _, prev := range v.cases {
			if prev.name == cur.name {
				return fmt.Errorf("duplicate case %q", cur.name)
			}
		}
		v.cases = append(v.cases, *cur)
		cur = nil
		return nil
	}
	for i, line := range strings.Split(text, "\n") {
		where := fmt.Sprintf("line %d", i+1)
		line = strings.TrimSpace(line)
		if line == "" {
			if err := finish(); err != nil {
				return framingVector{}, fmt.Errorf("%s: %w", where, err)
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) > 1<<20 {
			return framingVector{}, fmt.Errorf("%s: too long", where)
		}
		key, rest, _ := strings.Cut(line, " ")
		rest = strings.TrimSpace(rest)
		switch key {
		case "const":
			if cur != nil {
				return framingVector{}, fmt.Errorf("%s: const inside a case", where)
			}
			name, valText, ok := strings.Cut(rest, " ")
			if !ok {
				return framingVector{}, fmt.Errorf("%s: const needs a name and a value", where)
			}
			val, err := strconv.Atoi(strings.TrimSpace(valText))
			if err != nil || val < 0 {
				return framingVector{}, fmt.Errorf("%s: bad number %q", where, valText)
			}
			switch name {
			case "flag_final":
				if v.sawFlag {
					return framingVector{}, fmt.Errorf("duplicate flag_final")
				}
				if val > 255 {
					return framingVector{}, fmt.Errorf("flag_final does not fit a byte")
				}
				v.flagFinal = val
				v.sawFlag = true
			case "max_fragment_payload":
				if v.sawFragment {
					return framingVector{}, fmt.Errorf("duplicate max_fragment_payload")
				}
				v.maxFragment = val
				v.sawFragment = true
			case "max_wire_message":
				if v.sawMessage {
					return framingVector{}, fmt.Errorf("duplicate max_wire_message")
				}
				v.maxMessage = val
				v.sawMessage = true
			default:
				return framingVector{}, fmt.Errorf("%s: unknown const %q", where, name)
			}
		case "case", "recv":
			if err := finish(); err != nil {
				return framingVector{}, fmt.Errorf("%s: %w", where, err)
			}
			if rest == "" || strings.Contains(rest, " ") {
				return framingVector{}, fmt.Errorf("%s: %s needs one name", where, key)
			}
			cur = &framingCase{name: rest, recvOnly: key == "recv", max: -1}
		case "max":
			if cur == nil {
				return framingVector{}, fmt.Errorf("%s: max outside a case", where)
			}
			if cur.recvOnly {
				return framingVector{}, fmt.Errorf("%s: max in a recv case", where)
			}
			if cur.max >= 0 {
				return framingVector{}, fmt.Errorf("%s: duplicate max", where)
			}
			val, err := strconv.Atoi(rest)
			if err != nil || val < 0 {
				return framingVector{}, fmt.Errorf("%s: bad max %q", where, rest)
			}
			cur.max = val
		case "msg":
			if cur == nil {
				return framingVector{}, fmt.Errorf("%s: msg outside a case", where)
			}
			if cur.msg != nil {
				return framingVector{}, fmt.Errorf("%s: duplicate msg", where)
			}
			msg, err := hex.DecodeString(rest)
			if err != nil {
				return framingVector{}, fmt.Errorf("%s: %w", where, err)
			}
			if msg == nil {
				msg = []byte{}
			}
			cur.msg = msg
		case "frag":
			if cur == nil {
				return framingVector{}, fmt.Errorf("%s: frag outside a case", where)
			}
			frag, err := hex.DecodeString(rest)
			if err != nil {
				return framingVector{}, fmt.Errorf("%s: %w", where, err)
			}
			if len(frag) == 0 {
				return framingVector{}, fmt.Errorf("%s: fragment needs a flags byte", where)
			}
			cur.frag = append(cur.frag, frag)
		default:
			return framingVector{}, fmt.Errorf("%s: unknown line", where)
		}
	}
	if err := finish(); err != nil {
		return framingVector{}, err
	}
	if !v.sawFlag || !v.sawFragment || !v.sawMessage {
		return framingVector{}, fmt.Errorf("vector is missing a const")
	}
	if len(v.cases) == 0 {
		return framingVector{}, fmt.Errorf("vector has no cases")
	}
	return v, nil
}

func TestFramingVector(t *testing.T) {
	v := loadFramingVector(t)
	if v.flagFinal != int(FlagFinal) {
		t.Fatalf("FlagFinal = %#x, vector has %#x", FlagFinal, v.flagFinal)
	}
	if v.maxFragment != MaxFragmentPayload {
		t.Fatalf("MaxFragmentPayload = %d, vector has %d", MaxFragmentPayload, v.maxFragment)
	}
	if v.maxMessage != MaxWireMessage {
		t.Fatalf("MaxWireMessage = %d, vector has %d", MaxWireMessage, v.maxMessage)
	}
	for _, c := range v.cases {
		if !c.recvOnly {
			var got [][]byte
			err := SendFragmented(func(b []byte) error {
				got = append(got, bytes.Clone(b))
				return nil
			}, c.msg, c.max)
			if err != nil {
				t.Fatalf("case %s: send: %v", c.name, err)
			}
			if len(got) != len(c.frag) {
				t.Fatalf("case %s: %d fragments, vector has %d", c.name, len(got), len(c.frag))
			}
			for i := range c.frag {
				if !bytes.Equal(got[i], c.frag[i]) {
					t.Fatalf("case %s fragment %d: framer %s, vector %s",
						c.name, i, hex.EncodeToString(got[i]), hex.EncodeToString(c.frag[i]))
				}
			}
		}
		n := 0
		msg, err := RecvFragmented(context.Background(), func(context.Context) ([]byte, error) {
			if n >= len(c.frag) {
				return nil, fmt.Errorf("framer read past the vector")
			}
			n++
			return c.frag[n-1], nil
		})
		if err != nil {
			t.Fatalf("case %s: recv: %v", c.name, err)
		}
		if n != len(c.frag) {
			t.Fatalf("case %s: recv stopped after %d of %d fragments", c.name, n, len(c.frag))
		}
		if !bytes.Equal(msg, c.msg) {
			t.Fatalf("case %s: reassembled %s, vector message %s",
				c.name, hex.EncodeToString(msg), hex.EncodeToString(c.msg))
		}
	}
}

// TestRecvFragmentedRefusals covers what the receiver refuses. No vector
// line can carry a 16 MiB message, so the fragments are built from the
// constants the vector pins. player/tools/check-pigeon-framing makes the
// same checks against the C++ framer.
func TestRecvFragmentedRefusals(t *testing.T) {
	// feed returns a recv that hands out frags in order.
	feed := func(frags [][]byte) func(context.Context) ([]byte, error) {
		n := 0
		return func(context.Context) ([]byte, error) {
			if n >= len(frags) {
				return nil, fmt.Errorf("framer read past the last fragment")
			}
			n++
			return frags[n-1], nil
		}
	}

	_, err := RecvFragmented(context.Background(), feed([][]byte{{0x00, 0x5a}, {}}))
	if !errors.Is(err, ErrFraming) {
		t.Fatalf("a fragment with no flags byte: %v, want ErrFraming", err)
	}

	// Fill to just under the cap with the largest non-final fragments.
	full := make([]byte, 1+MaxFragmentPayload)
	var under [][]byte
	room := MaxWireMessage
	for room >= MaxFragmentPayload {
		under = append(under, full)
		room -= MaxFragmentPayload
	}

	over := make([]byte, 1+room+1)
	over[0] = FlagFinal
	_, err = RecvFragmented(context.Background(), feed(append(under[:len(under):len(under)], over)))
	if !errors.Is(err, ErrFraming) {
		t.Fatalf("a message one byte over MaxWireMessage: %v, want ErrFraming", err)
	}

	exact := make([]byte, 1+room)
	exact[0] = FlagFinal
	msg, err := RecvFragmented(context.Background(), feed(append(under[:len(under):len(under)], exact)))
	if err != nil {
		t.Fatalf("a message of exactly MaxWireMessage: %v", err)
	}
	if len(msg) != MaxWireMessage {
		t.Fatalf("the largest message reassembled to %d bytes, want %d", len(msg), MaxWireMessage)
	}
}
