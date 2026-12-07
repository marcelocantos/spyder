// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#pragma once
#include <memory>
#include <string>

namespace spyder { class WsConnection; }

// Spyder player core — H.264 stream glass.
// Connects to the stream relay (spyder serve) at host:port, pairs with the
// server registered under `serverName`, decodes H.264 via VideoDecoder,
// renders via SDL, forwards input. Blocks until quit.
// Returns 0 on success, non-zero on error.
// 🎯T156.7 headless oracle mode: full wire bridge (SessionConfig apply,
// DeviceInfo report incl. capability bits, SP2I forwarding, SP2T) with no
// GPU/GUI presentation. Scripted device-local input is injected at the
// upstream-event boundary; declared device facts are configurable per run.
struct PlayerOptions {
    bool headless = false;
    std::string scriptPath;        // InputScript file (see src/InputScript.h)
    std::string tracePath;         // JSONL trace of injected/observed traffic
    int accelOverride = -1;        // -1 auto, 0 declare-none, 1 declare-present
    int deviceClassOverride = -1;  // wire deviceClass (1 phone, 2 tablet, 3 desktop)
    bool exitAfterScript = false;  // quit once the script has fully played
    int initialW = 0, initialH = 0; // glass geometry override (oracle parity)

    // 🎯T93.3 pigeon: run the session over this already-open wire (a pigeon
    // `wire/<server>` stream) instead of the relay WebSocket, and leave SDL
    // initialised on return so the catalogue picker can take the screen back.
    std::shared_ptr<spyder::WsConnection> connection;
    bool keepSdl = false;
    // Why the session loop ended (set when non-null).
    enum class End { Error, UserQuit, WireClosed, ScriptDone };
    End* endReason = nullptr;
};

int playerCore(const std::string& host, int port,
               const std::string& serverName = "server",
               const PlayerOptions& opts = {});

// 🎯T93.3: the player bound to a spyder daemon over pigeon (player_pigeon.cpp).
struct PigeonOptions {
    std::string token;           // pairing token (pigeon_token); pairs first when set
    bool autoConfirm = false;    // accept the confirmation code without a human
    std::string serverName;      // preselect this catalogue entry once (server_name)
    std::string caFile;          // trust this relay certificate (PEM)
    bool insecureSkipVerify = false;
    std::string relayOverride;   // "host:port" to dial instead of the binding's relay
    std::string storeDir;        // desktop: keep identity/binding here
    bool forget = false;         // drop the stored binding first
    bool exitAfterSession = false; // quit instead of returning to the list
    bool lan = true;             // false: never try pigeon's LAN path (relay only)
};

// True when a binding is stored (storeDir: desktop override, else default).
bool pigeonBound(const std::string& storeDir = {});
int playerPigeon(const PigeonOptions&, const PlayerOptions& = {});
