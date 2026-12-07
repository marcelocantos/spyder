// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Oracle for 🎯T270: after installSignalHandlers(), a write the OS refuses
// fails with EPIPE instead of killing the player with SIGPIPE. (On iOS a UDP
// send to the LAN while the Local Network permission is undecided raised
// SIGPIPE and killed the player with no crash report.) A process that does
// not ignore SIGPIPE dies at the write below, which fails this check.
// Run via `make -C player check-sigpipe`.

#include <player/Signal.h>

#include <cerrno>
#include <cstdio>
#include <sys/socket.h>
#include <unistd.h>

namespace spyder::appchannel {
void flush(int) {} // Signal.cpp's crash path forwards here; not exercised
} // namespace spyder::appchannel

int main() {
    spyder::installSignalHandlers();
    int sv[2];
    if (socketpair(AF_UNIX, SOCK_STREAM, 0, sv) != 0) {
        std::perror("socketpair");
        return 2;
    }
    close(sv[1]); // the peer is gone: the next write raises SIGPIPE
    const char byte = 'x';
    const ssize_t n = write(sv[0], &byte, 1);
    const int err = errno;
    close(sv[0]);
    if (n == -1 && err == EPIPE) {
        std::printf("check-sigpipe: ok (write to a closed peer failed with EPIPE; process lives)\n");
        return 0;
    }
    std::printf("check-sigpipe: FAIL (write returned %zd, errno %d)\n", n, err);
    return 1;
}
