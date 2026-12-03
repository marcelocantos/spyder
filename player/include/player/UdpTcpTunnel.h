// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
#pragma once

#include <cstdint>

namespace spyder {

// Carries the player's pigeon UDP traffic over one TCP connection that a
// host opens into the device (iOS: go-ios `ios forward` over usbmux), for lab
// devices whose network path to the relay is unusable. The player's pigeon
// client dials 127.0.0.1:udpPort as its relay; datagrams travel as
// [u16 big-endian length][payload] frames over the TCP connection accepted
// on 127.0.0.1:tcpPort, and the host side hands them to a real relay.
// Starts background threads and returns immediately; false if a socket could
// not be bound. Development/lab use only; off unless explicitly requested.
bool startUdpTcpTunnel(uint16_t tcpPort, uint16_t udpPort);

} // namespace spyder
