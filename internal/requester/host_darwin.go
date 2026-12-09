// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin && cgo

package requester

/*
#include <libproc.h>
#include <sys/proc_info.h>
#include <arpa/inet.h>
#include <stdlib.h>
#include <time.h>

// find_tcp_pids fills out with the pids that own a TCP socket whose local
// port is lport and foreign port is fport (the caller has already limited
// both ends to loopback, so ports identify the connection). It gives up
// after budget_ms and reports the pids found so far. It returns the number
// found, which may exceed max; only max are stored. A negative return means
// the process list could not be read.
static int find_tcp_pids(int lport, int fport, int *out, int max, int budget_ms) {
	struct timespec t0, t;
	clock_gettime(CLOCK_MONOTONIC, &t0);
	int npids = proc_listpids(PROC_ALL_PIDS, 0, NULL, 0) / (int)sizeof(int);
	if (npids <= 0) return -1;
	npids += 64;
	int *pids = malloc(sizeof(int) * npids);
	if (!pids) return -1;
	int got = proc_listpids(PROC_ALL_PIDS, 0, pids, (int)(sizeof(int) * npids)) / (int)sizeof(int);
	int found = 0;
	for (int i = 0; i < got; i++) {
		clock_gettime(CLOCK_MONOTONIC, &t);
		long ms = (t.tv_sec - t0.tv_sec) * 1000 + (t.tv_nsec - t0.tv_nsec) / 1000000;
		if (ms > budget_ms) break;
		int pid = pids[i];
		if (pid <= 0) continue;
		int sz = proc_pidinfo(pid, PROC_PIDLISTFDS, 0, NULL, 0);
		if (sz <= 0) continue;
		struct proc_fdinfo *fds = malloc(sz);
		if (!fds) continue;
		sz = proc_pidinfo(pid, PROC_PIDLISTFDS, 0, fds, sz);
		int nfds = sz > 0 ? sz / (int)sizeof(struct proc_fdinfo) : 0;
		for (int j = 0; j < nfds; j++) {
			if (fds[j].proc_fdtype != PROX_FDTYPE_SOCKET) continue;
			struct socket_fdinfo si;
			if (proc_pidfdinfo(pid, fds[j].proc_fd, PROC_PIDFDSOCKETINFO, &si, sizeof(si)) != (int)sizeof(si)) continue;
			if (si.psi.soi_kind != SOCKINFO_TCP) continue;
			struct in_sockinfo *in = &si.psi.soi_proto.pri_tcp.tcpsi_ini;
			if (ntohs((unsigned short)in->insi_lport) == lport && ntohs((unsigned short)in->insi_fport) == fport) {
				if (found < max) out[found] = pid;
				found++;
				break;
			}
		}
		free(fds);
	}
	free(pids);
	return found;
}
*/
import "C"

import (
	"context"
	"fmt"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	maxClientPIDs = 8
	libprocBudget = 1500 // milliseconds
)

type systemHost struct{}

// System is the real machine's process view: libproc for socket owners,
// KERN_PROCARGS2 for names and environments (same user only).
func System() Host { return systemHost{} }

func (systemHost) ClientPIDs(ctx context.Context, client, server netip.AddrPort) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out [maxClientPIDs]C.int
	n := int(C.find_tcp_pids(C.int(client.Port()), C.int(server.Port()),
		(*C.int)(unsafe.Pointer(&out[0])), maxClientPIDs, libprocBudget))
	if n < 0 {
		return nil, fmt.Errorf("requester: cannot list processes")
	}
	pids := make([]int, 0, min(n, maxClientPIDs))
	for i := 0; i < n && i < maxClientPIDs; i++ {
		pids = append(pids, int(out[i]))
	}
	return pids, nil
}

func (systemHost) Process(pid int) (string, string) {
	buf, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", ""
	}
	return parseProcArgs(buf, ThreadEnv)
}
