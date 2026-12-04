// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T219.4 Player half of in-app purchases on the glass.
//
// The server (a ge stream-server build) sends SP2P (wire::IapRequest) to the
// primary glass; this object answers with SP2p (wire::IapResult):
//   Buy     → show the simulated purchase sheet; answer Purchased / Cancelled
//             / Failed. A bought non-consumable is added to the ledger.
//   Restore → answer Restored with the ledger (no sheet).
//   Cancel  → dismiss that request's sheet, no answer.
// The ledger is this glass's record of what it bought for one game, kept in
// a small text file beside the game's durable db, so it outlives a session
// (and a server restart) the way a store account does.
#pragma once

#include <cstddef>
#include <cstdint>
#include <memory>
#include <string>
#include <vector>

namespace spyder {

class PlayerWireBridge;

class PlayerIap {
public:
    // `ledgerPath` empty = in-memory ledger for this process only.
    PlayerIap(std::string game, std::string ledgerPath);
    ~PlayerIap();  // dismisses any open sheet

    PlayerIap(const PlayerIap&) = delete;
    PlayerIap& operator=(const PlayerIap&) = delete;

    // Main loop, after wire.pump(): handle new SP2P, send finished answers.
    void service(PlayerWireBridge& wire);

private:
    struct Impl;
    std::unique_ptr<Impl> i_;
};

// Codec (exposed for tools/check-iap.cpp).
struct IapRequestMsg {
    std::uint8_t  kind = 0;
    std::uint8_t  productType = 0;
    std::uint32_t requestId = 0;
    std::string   productId, title, price;
};
bool decodeIapRequest(const std::uint8_t* p, std::size_t n, IapRequestMsg& out);
std::vector<std::uint8_t> encodeIapResult(std::uint8_t kind, std::uint8_t status,
                                          std::uint32_t requestId, const std::string& reason,
                                          const std::vector<std::string>& restored = {});

} // namespace spyder
