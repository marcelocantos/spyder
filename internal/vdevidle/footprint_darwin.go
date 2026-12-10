// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin && cgo

package vdevidle

/*
#include <libproc.h>
#include <sys/resource.h>

static long long phys_footprint(int pid) {
	struct rusage_info_v2 ri;
	if (proc_pid_rusage(pid, RUSAGE_INFO_V2, (rusage_info_t *)&ri) != 0) {
		return -1;
	}
	return (long long)ri.ri_phys_footprint;
}
*/
import "C"

// footprint is the process's physical footprint, the figure Activity
// Monitor shows as Memory: its dirty and compressed private memory,
// without the shared clean pages that make a simulator's summed RSS
// several times what it costs the host.
func footprint(pid int) (int64, bool) {
	fp := int64(C.phys_footprint(C.int(pid)))
	return fp, fp >= 0
}
