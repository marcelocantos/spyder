// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T219.4 — see include/player/PlayerIap.h.

#include <player/PlayerIap.h>
#include <player/PlayerWireBridge.h>
#include <wire/Protocol.h>

#include "IapSheet.h"

#include <spdlog/spdlog.h>

#include <algorithm>
#include <cstring>
#include <cstdio>
#include <fstream>
#include <map>
#include <mutex>
#include <set>
#include <utility>

namespace spyder {

// ── codec (mirrors ge's src/iap_glass.cpp; the wire is the contract) ──

namespace {

bool readString(const std::uint8_t* p, std::size_t n, std::size_t& off, std::size_t len,
                std::string& out) {
    if (len > wire::kIapMaxString || off > n || n - off < len) return false;
    out.assign(reinterpret_cast<const char*>(p + off), len);
    off += len;
    return true;
}

std::string clamp(const std::string& s) {
    return s.size() > wire::kIapMaxString ? s.substr(0, wire::kIapMaxString) : s;
}

} // namespace

bool decodeIapRequest(const std::uint8_t* p, std::size_t n, IapRequestMsg& out) {
    if (!p || n < sizeof(wire::IapRequest)) return false;
    wire::IapRequest h{};
    std::memcpy(&h, p, sizeof(h));
    if (h.magic != wire::kIapRequestMagic || h.version < 1) return false;
    if (h.headerBytes < sizeof(h) || h.headerBytes > n) return false;
    std::size_t off = h.headerBytes;
    out.kind        = h.kind;
    out.productType = h.productType;
    out.requestId   = h.requestId;
    return readString(p, n, off, h.idLen, out.productId) &&
           readString(p, n, off, h.titleLen, out.title) &&
           readString(p, n, off, h.priceLen, out.price);
}

std::vector<std::uint8_t> encodeIapResult(std::uint8_t kind, std::uint8_t status,
                                          std::uint32_t requestId, const std::string& reasonIn,
                                          const std::vector<std::string>& restored) {
    const std::string reason = clamp(reasonIn);
    const std::size_t count = std::min<std::size_t>(restored.size(), wire::kIapMaxRestored);
    wire::IapResult h{};
    h.kind        = kind;
    h.status      = status;
    h.requestId   = requestId;
    h.reasonLen   = static_cast<std::uint16_t>(reason.size());
    h.count       = static_cast<std::uint16_t>(count);
    h.headerBytes = sizeof(h);
    std::vector<std::uint8_t> out(sizeof(h));
    std::memcpy(out.data(), &h, sizeof(h));
    out.insert(out.end(), reason.begin(), reason.end());
    for (std::size_t i = 0; i < count; ++i) {
        const std::string id = clamp(restored[i]);
        const auto len = static_cast<std::uint16_t>(id.size());
        out.push_back(static_cast<std::uint8_t>(len & 0xFF));
        out.push_back(static_cast<std::uint8_t>(len >> 8));
        out.insert(out.end(), id.begin(), id.end());
    }
    return out;
}

// ── PlayerIap ──────────────────────────────────────────────────────────

struct PlayerIap::Impl {
    std::string game;
    std::string ledgerPath;
    std::set<std::string> ledger;  // non-consumables bought for `game`

    // Requests whose sheet is showing. Main thread only.
    struct Open {
        std::string productId;
        bool consumable = false;
    };
    std::map<std::uint32_t, Open> open;
    // Sheet answers. The sheet may answer on another thread (Android UI) and
    // after this object is gone, so its callback holds the inbox, not us.
    struct Answer {
        std::uint32_t requestId;
        iapsheet::Choice choice;
        std::string reason;
    };
    struct Inbox {
        std::mutex mu;
        std::vector<Answer> answers;
    };
    std::shared_ptr<Inbox> inbox = std::make_shared<Inbox>();

    void loadLedger() {
        if (ledgerPath.empty()) return;
        std::ifstream in(ledgerPath);
        std::string line;
        while (std::getline(in, line)) {
            if (!line.empty()) ledger.insert(line);
        }
        SPDLOG_INFO("PlayerIap: ledger for '{}' has {} product(s) ({})", game,
                    ledger.size(), ledgerPath);
    }

    void saveLedger() {
        if (ledgerPath.empty()) return;
        const std::string tmp = ledgerPath + ".tmp";
        {
            std::ofstream out(tmp, std::ios::trunc);
            for (const auto& id : ledger) out << id << '\n';
            if (!out) {
                SPDLOG_WARN("PlayerIap: could not write ledger {}", tmp);
                return;
            }
        }
        std::rename(tmp.c_str(), ledgerPath.c_str());
    }

    static void sendTo(PlayerWireBridge& wire, const std::vector<std::uint8_t>& payload) {
        if (!wire.sendIapResult(payload)) {
            SPDLOG_WARN("PlayerIap: SP2p not sent (wire closed)");
        }
    }

    void onRequest(PlayerWireBridge& wire, const std::vector<std::uint8_t>& raw) {
        IapRequestMsg m;
        if (!decodeIapRequest(raw.data(), raw.size(), m)) {
            SPDLOG_WARN("PlayerIap: malformed SP2P ({} bytes) — ignored", raw.size());
            return;
        }
        switch (m.kind) {
        case wire::kIapKindBuy: {
            const bool consumable = m.productType == wire::kIapProductConsumable;
            if (!open.empty()) {
                sendTo(wire, encodeIapResult(m.kind, wire::kIapStatusFailed, m.requestId,
                                             "another purchase sheet is open"));
                return;
            }
            open[m.requestId] = {m.productId, consumable};
            SPDLOG_INFO("PlayerIap: SP2P buy request {} '{}' ({}, {}) — showing the "
                        "simulated purchase sheet", m.requestId, m.productId, m.title, m.price);
            iapsheet::Listing l;
            l.requestId  = m.requestId;
            l.productId  = m.productId;
            l.title      = m.title.empty() ? m.productId : m.title;
            l.price      = m.price;
            l.game       = game;
            l.consumable = consumable;
            iapsheet::show(l, [box = inbox](std::uint32_t req, iapsheet::Choice c,
                                            std::string why) {
                std::lock_guard lk(box->mu);
                box->answers.push_back({req, c, std::move(why)});
            });
            break;
        }
        case wire::kIapKindRestore: {
            std::vector<std::string> ids(ledger.begin(), ledger.end());
            SPDLOG_INFO("PlayerIap: SP2P restore request {} → {} product(s)", m.requestId,
                        ids.size());
            sendTo(wire, encodeIapResult(m.kind, wire::kIapStatusRestored, m.requestId, {}, ids));
            break;
        }
        case wire::kIapKindCancel: {
            if (open.erase(m.requestId) > 0) {
                SPDLOG_INFO("PlayerIap: SP2P cancel request {} — dismissing its sheet",
                            m.requestId);
                iapsheet::dismiss(m.requestId);
            }
            break;
        }
        default:
            SPDLOG_WARN("PlayerIap: SP2P kind {} not understood — ignored", m.kind);
            break;
        }
    }

    void sendAnswers(PlayerWireBridge& wire) {
        std::vector<Answer> ready;
        {
            std::lock_guard lk(inbox->mu);
            ready.swap(inbox->answers);
        }
        std::vector<std::pair<Answer, Open>> toSend;
        for (auto& a : ready) {
            auto it = open.find(a.requestId);
            if (it == open.end()) continue;  // cancelled meanwhile
            toSend.push_back({std::move(a), it->second});
            open.erase(it);
        }
        for (auto& [a, o] : toSend) {
            std::uint8_t status = wire::kIapStatusFailed;
            if (a.choice == iapsheet::Choice::Buy) {
                status = wire::kIapStatusPurchased;
                if (!o.consumable && ledger.insert(o.productId).second) saveLedger();
            } else if (a.choice == iapsheet::Choice::Cancel) {
                status = wire::kIapStatusCancelled;
            }
            SPDLOG_INFO("PlayerIap: request {} '{}' → {}{}", a.requestId, o.productId,
                        status == wire::kIapStatusPurchased   ? "Buy (simulated)"
                        : status == wire::kIapStatusCancelled ? "Cancel"
                                                              : "Failed: ",
                        status == wire::kIapStatusFailed ? a.reason : "");
            sendTo(wire, encodeIapResult(wire::kIapKindBuy, status, a.requestId, a.reason));
        }
    }
};

PlayerIap::PlayerIap(std::string game, std::string ledgerPath)
    : i_(std::make_unique<Impl>()) {
    i_->game = std::move(game);
    i_->ledgerPath = std::move(ledgerPath);
    i_->loadLedger();
}

PlayerIap::~PlayerIap() {
    for (const auto& [id, _] : i_->open) iapsheet::dismiss(id);
}

void PlayerIap::service(PlayerWireBridge& wire) {
    std::vector<std::vector<std::uint8_t>> reqs;
    if (wire.pollIapRequests(reqs)) {
        for (const auto& r : reqs) i_->onRequest(wire, r);
    }
    i_->sendAnswers(wire);
}

} // namespace spyder
