// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// PigeonLink — the player's binding to a spyder daemon over pigeon
// (🎯T93.3). Transport layer only: it pairs with a token, reconnects with the
// stored binding, keeps the daemon's stream-server catalogue, and opens a
// `wire/<server>` stream as a WsConnection, so PlayerWireBridge runs the
// same stream wire over pigeon that it runs over the WebSocket relay.
//
// Contract with the daemon (spyder 🎯T93.2):
//   catalog          daemon → player JSON {"v":1,"servers":[{"name",
//                    "orientation","transports"}]} on open and on change
//   wire/<server>    the stream wire, both directions
// Each catalog message is one pigeon message of JSON. Each wire message is
// one or more pigeon messages: byte 0 is flags (bit 0 = final fragment,
// bits 1-7 reserved), bytes 1.. payload (at most 1 MiB - 18); the receiver
// concatenates until the final fragment and caps a message at 16 MiB. The
// player ends a wire with CloseWrite. Spyder's side of this contract is
// documented in docs/streaming-data-plane-plan.md (Pigeon path).
#pragma once

#include <player/WebSocketClient.h>

#include <cstdint>
#include <functional>
#include <memory>
#include <string>
#include <vector>

namespace spyder {

class PigeonLink {
public:
    struct Config {
        std::string caFile;             // trust this relay certificate (PEM)
        bool insecureSkipVerify = false; // development relays only
        std::string relayOverride;      // "host:port": dial here, not the binding's relay
        bool lan = true;                // false: stay on the relay (no LAN upgrade)
    };

    struct Server {
        std::string name;
        std::string orientation; // as the server advertised it ("landscape", ...), may be empty
        std::vector<std::string> transports;
    };

    // Lifecycle as the picker shows it.
    enum class State { Unbound, Pairing, Connecting, Connected, Disconnected };

    explicit PigeonLink(Config);
    ~PigeonLink();
    PigeonLink(const PigeonLink&) = delete;
    PigeonLink& operator=(const PigeonLink&) = delete;

    // A stored binding exists (identity + pairing record).
    bool bound() const;
    // The bound daemon's pigeon instance ID ("" when unbound).
    std::string peerInstanceID() const;
    // Drop the stored binding (the identity stays).
    void forget();

    // Pair with a token (base64url text, as spyder prints it). Blocks.
    // confirm(code) is called with the 6-digit confirmation code once the
    // handshake completes and returns this side's verdict. On success the
    // binding is stored and true is returned.
    bool pair(const std::string& token, const std::function<bool(const std::string&)>& confirm,
              std::string* error = nullptr);

    // Open a session to the bound daemon and its catalog stream. Blocks.
    bool connect(std::string* error = nullptr);
    // Tear the session down (closes any wire connection first).
    void disconnect();

    State state() const;

    // Android 17 local network protection (LocalNetwork.h): a session opened
    // without the permission stays on the relay. lanAwaitsPermission: the
    // system prompt is still showing. lanUpgradeReady: the permission has
    // been granted since, so a reconnect would take the LAN path. Both poll
    // the permission at most twice a second.
    //
    // iOS has no query for its Local Network permission, and while its
    // prompt is unanswered the LAN dial inside pigeon_connect blocks
    // (🎯T270). connect therefore gives the LAN attempt a deadline: past it
    // the attempt is abandoned and the session opens on the relay alone.
    // lanAwaitsPermission then holds until the abandoned dial returns, and
    // lanUpgradeReady turns true if it returns on the LAN path.
    bool lanAwaitsPermission() const;
    bool lanUpgradeReady() const;
    // The latest catalogue and a counter bumped on every update.
    std::vector<Server> catalog(uint64_t* generation = nullptr) const;

    // Open `wire/<serverName>` on the live session. Null when not connected.
    std::shared_ptr<WsConnection> openWire(const std::string& serverName);

private:
    struct Impl;
    std::shared_ptr<Impl> i_;
};

} // namespace spyder
