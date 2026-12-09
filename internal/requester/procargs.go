// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package requester

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
)

// parseProcArgs reads a KERN_PROCARGS2 buffer: an int32 argc, the
// executable path, NUL padding, argc arguments, then the environment as
// NUL-separated KEY=VALUE strings. It returns the executable's base name
// and the value of wantEnv ("" when absent).
func parseProcArgs(buf []byte, wantEnv string) (name, envValue string) {
	if len(buf) < 4 {
		return "", ""
	}
	argc := int(binary.LittleEndian.Uint32(buf[:4]))
	rest := buf[4:]
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return "", ""
	}
	name = filepath.Base(string(rest[:end]))
	rest = bytes.TrimLeft(rest[end:], "\x00")
	for i := 0; i < argc; i++ {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			return name, ""
		}
		rest = rest[end+1:]
	}
	prefix := wantEnv + "="
	for len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			end = len(rest)
		}
		if entry := string(rest[:end]); len(entry) >= len(prefix) && entry[:len(prefix)] == prefix {
			return name, entry[len(prefix):]
		}
		if end == len(rest) {
			break
		}
		rest = rest[end+1:]
	}
	return name, ""
}
