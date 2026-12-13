// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

/*
#include <dlfcn.h>
#include <libproc.h>
#include <sys/types.h>

typedef pid_t (*responsible_fn)(pid_t);

// The responsibility call is private to libsystem; resolve it at run
// time so a macOS that drops it costs only auto-recovery, not startup.
static responsible_fn resolve_responsible(void) {
	return (responsible_fn)dlsym(RTLD_DEFAULT, "responsibility_get_pid_responsible_for_pid");
}

static pid_t call_responsible(responsible_fn f, pid_t pid) { return f(pid); }
*/
import "C"

import (
	"sync"
	"unsafe"
)

var responsible = sync.OnceValue(func() C.responsible_fn { return C.resolve_responsible() })

// responsibilityKnown reports whether this macOS lets Spyder ask which
// process a pid's Local Network access is charged to.
func responsibilityKnown() bool { return responsible() != nil }

// responsibleFor names the process macOS charges privacy decisions
// (Local Network among them) to for pid: the app or launchd job that
// spawned its ancestry, not its parent. An adb server forked by a
// T3 shell is charged to T3; one Spyder starts is charged to Spyder.
// It returns 0, "" when unknown.
func responsibleFor(pid int) (int, string) {
	f := responsible()
	if pid <= 0 || f == nil {
		return 0, ""
	}
	r := int(C.call_responsible(f, C.pid_t(pid)))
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
