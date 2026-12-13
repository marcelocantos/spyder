// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

/*
#include <libproc.h>
#include <sys/types.h>
extern pid_t responsibility_get_pid_responsible_for_pid(pid_t);
*/
import "C"

import "unsafe"

// responsibleFor names the process macOS charges privacy decisions
// (Local Network among them) to for pid: the app or launchd job that
// spawned its ancestry, not its parent. An adb server forked by a
// T3 shell is charged to T3; one Spyder starts is charged to Spyder.
func responsibleFor(pid int) (int, string) {
	if pid <= 0 {
		return 0, ""
	}
	r := int(C.responsibility_get_pid_responsible_for_pid(C.pid_t(pid)))
	if r <= 0 {
		return 0, ""
	}
	buf := make([]byte, C.PROC_PIDPATHINFO_MAXSIZE)
	n := C.proc_pidpath(C.int(r), unsafe.Pointer(&buf[0]), C.uint32_t(len(buf)))
	if n <= 0 {
		return r, ""
	}
	return r, string(buf[:n])
}
