// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include "player_core.h"
#include <SDL3/SDL_main.h>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>

// Transport choice (🎯T93.3):
//   --pigeon-token <token>          pair with a spyder daemon, then play over pigeon
//   (a stored binding, no --host/--port)  play over pigeon
//   --host/--port, or no binding    the stream relay's WebSocket (unchanged)
// Pigeon flags: --pigeon-auto-confirm, --pigeon-ca <pem>, --pigeon-insecure,
// --pigeon-relay host:port, --pigeon-store <dir>, --pigeon-forget,
// --pigeon-exit-after-session; --name preselects a catalogue entry.
int main(int argc, char* argv[]) {
    std::string name = "server";
    std::string host = "localhost";
    int port = 3030;
    bool addrGiven = false, nameGiven = false, wsOnly = false;
    PigeonOptions po;
    PlayerOptions opts;
    for (int i = 1; i < argc; i++) {
        if (std::strcmp(argv[i], "--name") == 0 && i + 1 < argc) {
            name = argv[++i];
            nameGiven = true;
        } else if (std::strcmp(argv[i], "--host") == 0 && i + 1 < argc) {
            host = argv[++i];
            addrGiven = true;
        } else if (std::strcmp(argv[i], "--port") == 0 && i + 1 < argc) {
            port = std::atoi(argv[++i]);
            addrGiven = true;
        } else if (std::strcmp(argv[i], "--ws") == 0) {
            wsOnly = true;
        } else if (std::strcmp(argv[i], "--pigeon-token") == 0 && i + 1 < argc) {
            po.token = argv[++i];
        } else if (std::strcmp(argv[i], "--pigeon-auto-confirm") == 0) {
            po.autoConfirm = true;
        } else if (std::strcmp(argv[i], "--pigeon-ca") == 0 && i + 1 < argc) {
            po.caFile = argv[++i];
        } else if (std::strcmp(argv[i], "--pigeon-insecure") == 0) {
            po.insecureSkipVerify = true;
        } else if (std::strcmp(argv[i], "--pigeon-relay") == 0 && i + 1 < argc) {
            po.relayOverride = argv[++i];
        } else if (std::strcmp(argv[i], "--pigeon-store") == 0 && i + 1 < argc) {
            po.storeDir = argv[++i];
        } else if (std::strcmp(argv[i], "--pigeon-forget") == 0) {
            po.forget = true;
        } else if (std::strcmp(argv[i], "--pigeon-exit-after-session") == 0) {
            po.exitAfterSession = true;
        } else if (std::strcmp(argv[i], "--pigeon-no-lan") == 0) {
            po.lan = false;
        } else if (std::strcmp(argv[i], "--headless") == 0) {
            opts.headless = true;
        } else if (std::strcmp(argv[i], "--script") == 0 && i + 1 < argc) {
            opts.scriptPath = argv[++i];
        } else if (std::strcmp(argv[i], "--trace") == 0 && i + 1 < argc) {
            opts.tracePath = argv[++i];
        } else if (std::strcmp(argv[i], "--accel") == 0 && i + 1 < argc) {
            opts.accelOverride = std::atoi(argv[++i]);
        } else if (std::strcmp(argv[i], "--device-class") == 0 && i + 1 < argc) {
            const char* v = argv[++i];
            opts.deviceClassOverride = std::strcmp(v, "phone") == 0    ? 1
                                       : std::strcmp(v, "tablet") == 0 ? 2
                                       : std::strcmp(v, "desktop") == 0 ? 3
                                                                        : -1;
        } else if (std::strcmp(argv[i], "--exit-after-script") == 0) {
            opts.exitAfterScript = true;
        } else if (std::strcmp(argv[i], "--geometry") == 0 && i + 1 < argc) {
            int w = 0, h = 0;
            if (std::sscanf(argv[++i], "%dx%d", &w, &h) == 2 && w > 0 && h > 0) {
                opts.initialW = w;
                opts.initialH = h;
            }
        }
    }
#ifndef __EMSCRIPTEN__  // the browser glass has no pigeon C client (🎯T101.8 is its path)
    if (!wsOnly && (!po.token.empty() ||
                    (!addrGiven && !po.forget && pigeonBound(po.storeDir)))) {
        if (nameGiven) po.serverName = name;
        return playerPigeon(po, opts);
    }
#else
    (void)wsOnly;
    (void)addrGiven;
    (void)nameGiven;
#endif
    return playerCore(host, port, name, opts);
}
