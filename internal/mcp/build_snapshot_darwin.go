// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import "golang.org/x/sys/unix"

// cloneFile makes dst a copy-on-write clone of src (APFS). It fails
// across volumes and on filesystems without clones; the caller copies.
func cloneFile(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }
