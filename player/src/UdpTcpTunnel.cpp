// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include <player/UdpTcpTunnel.h>

#include <spdlog/spdlog.h>

#include <arpa/inet.h>
#include <netinet/in.h>
#include <sys/socket.h>
#include <unistd.h>

#include <atomic>
#include <cerrno>
#include <cstring>
#include <mutex>
#include <thread>
#include <vector>

namespace spyder {

namespace {

constexpr size_t kMaxDatagram = 65535;
constexpr size_t kFrameHeader = 2;

struct Tunnel {
    int udpFd = -1;
    int listenFd = -1;
    std::atomic<int> tcpFd{-1};
    std::mutex peerMu;
    sockaddr_in peer{};
    bool havePeer = false;
    std::mutex writeMu;
};

bool readExact(int fd, uint8_t* p, size_t n) {
    while (n > 0) {
        const ssize_t r = ::recv(fd, p, n, 0);
        if (r <= 0) {
            if (r < 0 && errno == EINTR) continue;
            return false;
        }
        p += r;
        n -= static_cast<size_t>(r);
    }
    return true;
}

bool writeAll(int fd, const uint8_t* p, size_t n) {
    while (n > 0) {
        const ssize_t w = ::send(fd, p, n, 0);
        if (w <= 0) {
            if (w < 0 && errno == EINTR) continue;
            return false;
        }
        p += w;
        n -= static_cast<size_t>(w);
    }
    return true;
}

sockaddr_in loopback(uint16_t port) {
    sockaddr_in a{};
    a.sin_family = AF_INET;
    a.sin_port = htons(port);
    a.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    return a;
}

// TCP → UDP: one accepted host connection at a time.
void acceptLoop(Tunnel* t) {
    for (;;) {
        const int fd = ::accept(t->listenFd, nullptr, nullptr);
        if (fd < 0) {
            if (errno == EINTR) continue;
            SPDLOG_WARN("UdpTcpTunnel: accept failed: {}", std::strerror(errno));
            return;
        }
        SPDLOG_INFO("UdpTcpTunnel: host connected");
        const int old = t->tcpFd.exchange(fd);
        if (old >= 0) ::close(old);
        std::vector<uint8_t> buf(kMaxDatagram);
        for (;;) {
            uint8_t hdr[kFrameHeader];
            if (!readExact(fd, hdr, kFrameHeader)) break;
            const size_t n = (size_t(hdr[0]) << 8) | hdr[1];
            if (!readExact(fd, buf.data(), n)) break;
            std::lock_guard<std::mutex> lk(t->peerMu);
            if (t->havePeer) {
                ::sendto(t->udpFd, buf.data(), n, 0,
                         reinterpret_cast<const sockaddr*>(&t->peer), sizeof(t->peer));
            }
        }
        SPDLOG_INFO("UdpTcpTunnel: host disconnected");
        int expected = fd;
        t->tcpFd.compare_exchange_strong(expected, -1);
        ::close(fd);
    }
}

// UDP → TCP: datagrams from the pigeon client.
void udpLoop(Tunnel* t) {
    std::vector<uint8_t> frame(kFrameHeader + kMaxDatagram);
    for (;;) {
        sockaddr_in from{};
        socklen_t fromLen = sizeof(from);
        const ssize_t n = ::recvfrom(t->udpFd, frame.data() + kFrameHeader, kMaxDatagram, 0,
                                     reinterpret_cast<sockaddr*>(&from), &fromLen);
        if (n < 0) {
            if (errno == EINTR) continue;
            SPDLOG_WARN("UdpTcpTunnel: recvfrom failed: {}", std::strerror(errno));
            return;
        }
        {
            std::lock_guard<std::mutex> lk(t->peerMu);
            t->peer = from;
            t->havePeer = true;
        }
        const int fd = t->tcpFd.load();
        if (fd < 0) continue;  // host not attached yet; QUIC retransmits
        frame[0] = static_cast<uint8_t>((n >> 8) & 0xff);
        frame[1] = static_cast<uint8_t>(n & 0xff);
        std::lock_guard<std::mutex> lk(t->writeMu);
        writeAll(fd, frame.data(), kFrameHeader + static_cast<size_t>(n));
    }
}

} // namespace

bool startUdpTcpTunnel(uint16_t tcpPort, uint16_t udpPort) {
    auto* t = new Tunnel();  // lives for the process
    t->udpFd = ::socket(AF_INET, SOCK_DGRAM, 0);
    t->listenFd = ::socket(AF_INET, SOCK_STREAM, 0);
    const int one = 1;
    ::setsockopt(t->listenFd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
    const sockaddr_in ua = loopback(udpPort);
    const sockaddr_in ta = loopback(tcpPort);
    if (t->udpFd < 0 || t->listenFd < 0 ||
        ::bind(t->udpFd, reinterpret_cast<const sockaddr*>(&ua), sizeof(ua)) != 0 ||
        ::bind(t->listenFd, reinterpret_cast<const sockaddr*>(&ta), sizeof(ta)) != 0 ||
        ::listen(t->listenFd, 1) != 0) {
        SPDLOG_ERROR("UdpTcpTunnel: could not bind udp {} / tcp {}: {}", udpPort, tcpPort,
                     std::strerror(errno));
        return false;
    }
    std::thread(acceptLoop, t).detach();
    std::thread(udpLoop, t).detach();
    SPDLOG_INFO("UdpTcpTunnel: pigeon relay 127.0.0.1:{} tunnelled via tcp 127.0.0.1:{}",
                udpPort, tcpPort);
    return true;
}

} // namespace spyder
