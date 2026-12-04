// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Whether the player may send traffic to the local network.
//
// Android 17 (API 37) blocks LAN traffic for an app that does not hold
// android.permission.ACCESS_LOCAL_NETWORK (local network protection; part of
// the NEARBY_DEVICES permission group). A blocked UDP send fails with EPERM,
// which pigeon reports as "LAN dial <addr> failed: send failed". The activity
// (LocalNetworkAccess.java) asks for the permission at launch; PigeonLink
// consults this before it lets pigeon_connect try the LAN path.
//
// Other platforms report Granted: iOS raises its own Local Network prompt on
// the first LAN packet (Info.plist NSLocalNetworkUsageDescription) and offers
// no query, and desktop has no such gate.
#pragma once

namespace spyder::localnet {

// Values match LocalNetworkAccess.java's state constants.
enum class Access {
    Granted = 0,    // held, or not required on this OS
    Pending = 1,    // the system prompt is showing
    Denied = 2,     // the user denied it (now, or on an earlier launch)
    NotGranted = 3, // not held and not asked this launch (request cancelled)
};

Access access();

inline const char* describe(Access a) {
    switch (a) {
    case Access::Granted: return "granted";
    case Access::Pending: return "pending";
    case Access::Denied: return "denied";
    case Access::NotGranted: return "not granted";
    }
    return "unknown";
}

} // namespace spyder::localnet
