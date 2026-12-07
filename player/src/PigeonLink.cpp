// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include <player/DeadlineCall.h>
#include <player/LocalNetwork.h>
#include <player/PigeonLink.h>
#include <player/SecretStore.h>

extern "C" {
#include <pigeon/pigeon.h>
#include <pigeon/connect.h>
#include <pigeon/pairing.h>
#include <pigeon/ngtcp2_transport.h>
}

#include <nlohmann/json.hpp>
#include <spdlog/spdlog.h>

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstring>
#include <deque>
#include <mutex>
#include <thread>

namespace spyder {

namespace {

constexpr const char* kIdentityKey = "pigeon.identity";
constexpr const char* kBindingKey = "pigeon.binding";
constexpr const char* kCatalogStream = "catalog";
// pigeon's LAN upgrade (pigeon 🎯T94): how long connect waits for spyder's
// sealed LAN offer after the handshake (spyder sends it at once), and how
// long the direct dial and challenge may take before staying on the relay.
constexpr int kLanWaitMs = 1500;
constexpr int kLanTimeoutMs = 3000;
// The deadline on a connect that tries the LAN path: the LAN wait and dial
// plus room for the relay handshake (tens of ms over USB, about a second via
// the public relay). On iOS an unanswered Local Network prompt blocks the LAN
// dial with no timeout (🎯T270); past this the attempt is abandoned and the
// session opens on the relay alone. A relay handshake slower than the slack
// costs one extra relay connect, and the abandoned attempt's own result
// still counts when it arrives.
constexpr auto kLanConnectDeadline = std::chrono::milliseconds(kLanWaitMs + kLanTimeoutMs + 3500);
// How often a relay session held back from the LAN path by the local-network
// permission re-reads that permission (a JNI call on Android).
constexpr auto kLanPermissionPoll = std::chrono::milliseconds(500);
constexpr const char* kWirePrefix = "wire/";
constexpr const char* kDefaultQuicPort = "4433"; // pigeon's raw-QUIC relay port

constexpr uint8_t kFlagFinal = 0x01;
// How long a closed wire waits for spyder to end its side before a reset.
constexpr auto kCloseGrace = std::chrono::milliseconds(1500);
// Largest fragment payload: one pigeon record less the flags byte.
constexpr size_t kMaxFragmentPayload = PIGEON_MAX_RECORD_PLAINTEXT - 1;
// Largest reassembled message (the daemon's cap too: its loopback relay's
// WebSocket read limit).
constexpr size_t kMaxMessage = 16u << 20;
// Receive buffer for one pigeon message.
constexpr size_t kRecvBuf = PIGEON_MAX_MSG;

// "https://host[:port][/path]" → host, port (the raw-QUIC port, which a
// relay URL names only when it is not the default; same rule as pigeon's Go
// quicAddr).
bool splitRelayURL(const std::string& url, std::string& host, std::string& port) {
    std::string rest = url;
    if (auto p = rest.find("://"); p != std::string::npos) rest = rest.substr(p + 3);
    if (auto p = rest.find('/'); p != std::string::npos) rest = rest.substr(0, p);
    port = kDefaultQuicPort;
    if (!rest.empty() && rest[0] == '[') {
        auto close = rest.find(']');
        if (close == std::string::npos) return false;
        host = rest.substr(1, close - 1);
        if (close + 1 < rest.size() && rest[close + 1] == ':') port = rest.substr(close + 2);
    } else if (auto colon = rest.rfind(':'); colon != std::string::npos) {
        host = rest.substr(0, colon);
        port = rest.substr(colon + 1);
    } else {
        host = rest;
    }
    return !host.empty() && !port.empty();
}

bool splitHostPort(const std::string& s, std::string& host, std::string& port) {
    return splitRelayURL("x://" + s, host, port);
}

const char* errName(int rv) {
    switch (rv) {
    case PIGEON_ERR_EOF: return "eof";
    case PIGEON_ERR_TRUNCATED: return "truncated";
    case PIGEON_ERR_RESET: return "reset";
    case PIGEON_ERR_AUTH: return "auth";
    case PIGEON_ERR_PROTOCOL: return "protocol";
    case PIGEON_ERR_ABORTED: return "aborted";
    case PIGEON_ERR_HANDSHAKE: return "handshake";
    case PIGEON_ERR_SESSION_LOST: return "session lost";
    case PIGEON_ERR_REJECTED: return "rejected";
    case PIGEON_ERR_TOKEN_EXPIRED: return "token expired";
    case PIGEON_ERR_TOKEN_USED: return "token used";
    case PIGEON_ERR_MALFORMED: return "malformed";
    case PIGEON_ERR_UNKNOWN_PEER: return "unknown peer (binding revoked?)";
    case PIGEON_ERR_TIMEOUT: return "timeout";
    default: return "error";
    }
}

// Reads one fragmented message from st. Returns false at the end of the
// stream or on error (rv holds the pigeon status).
bool recvFragmented(pigeon_stream* st, std::vector<uint8_t>& buf,
                    std::vector<uint8_t>& out, int& rv) {
    out.clear();
    for (;;) {
        rv = pigeon_stream_recv(st, buf.data(), buf.size());
        if (rv < 0) return false;
        if (rv == 0) { rv = PIGEON_ERR_PROTOCOL; return false; } // no flags byte
        const size_t n = static_cast<size_t>(rv);
        if (out.size() + n - 1 > kMaxMessage) { rv = PIGEON_ERR_TOO_LARGE; return false; }
        out.insert(out.end(), buf.begin() + 1, buf.begin() + static_cast<long>(n));
        if (buf[0] & kFlagFinal) return true; // bits 1..7 reserved: ignored
    }
}

int sendFragmented(pigeon_stream* st, const uint8_t* data, size_t len) {
    std::vector<uint8_t> frag;
    size_t off = 0;
    do {
        const size_t n = std::min(len - off, kMaxFragmentPayload);
        frag.resize(1 + n);
        frag[0] = (off + n == len) ? kFlagFinal : 0;
        if (n) std::memcpy(frag.data() + 1, data + off, n);
        off += n;
        if (int rv = pigeon_stream_send(st, frag.data(), frag.size()); rv != 0) return rv;
    } while (off < len);
    return 0;
}

// The stream wire over one pigeon `wire/<server>` stream. A reader thread
// reassembles messages into a queue; available() counts complete messages,
// the contract PlayerWireBridge::pump relies on.
class PigeonWire final : public WsConnection {
public:
    PigeonWire(pigeon_stream* st, std::string name) : st_(st), name_(std::move(name)) {
        reader_ = std::thread([this] { readLoop(); });
    }
    ~PigeonWire() override { close(); }

    void sendBinary(const void* data, size_t len) override {
        std::lock_guard<std::mutex> lk(sendMu_);
        if (closed_ || !st_) return;
        if (int rv = sendFragmented(st_, static_cast<const uint8_t*>(data), len); rv != 0) {
            SPDLOG_WARN("pigeon wire/{}: send failed ({})", name_, errName(rv));
            markClosed();
        }
    }
    void sendText(const std::string& text) override { sendBinary(text.data(), text.size()); }

    bool recvBinary(std::vector<char>& out) override {
        std::unique_lock<std::mutex> lk(mu_);
        cv_.wait(lk, [&] { return !queue_.empty() || readerDone_; });
        if (queue_.empty()) return false;
        auto& m = queue_.front();
        out.assign(m.begin(), m.end());
        queue_.pop_front();
        lastArrivalUs_ = arrivals_.empty() ? 0 : arrivals_.front();  // 🎯T220
        if (!arrivals_.empty()) arrivals_.pop_front();
        return true;
    }

    // Open while the stream runs or messages are still queued, so the tail
    // the server sent before it ended still reaches the bridge.
    bool isOpen() const override {
        std::lock_guard<std::mutex> lk(mu_);
        return !(closed_ || readerDone_) || !queue_.empty();
    }
    uint64_t lastRecvSteadyUs() const override { return lastArrivalUs_; }
    size_t available() override {
        std::lock_guard<std::mutex> lk(mu_);
        return queue_.size();
    }
    void setMessageTap(uint32_t magic,
                       std::function<void(const char*, size_t)> tap) override {
        std::lock_guard<std::mutex> lk(tapMu_);
        tapMagic_ = tap ? magic : 0;
        tap_ = std::move(tap);
    }

    // Contract: the player ends its wire with CloseWrite; spyder then
    // detaches the session and closes its side, which ends the reader. If
    // that does not happen promptly, reset the stream to wake the reader.
    void close() override {
        bool graceful = false;
        {
            std::lock_guard<std::mutex> lk(sendMu_);
            if (st_ && !closed_) {
                closed_ = true;
                graceful = pigeon_stream_close_write(st_) == 0;
                if (!graceful) pigeon_stream_reset(st_);
            }
        }
        if (graceful) {
            std::unique_lock<std::mutex> lk(mu_);
            if (!cv_.wait_for(lk, kCloseGrace, [&] { return readerDone_; })) {
                lk.unlock();
                std::lock_guard<std::mutex> slk(sendMu_);
                pigeon_stream_reset(st_);
            }
        }
        if (reader_.joinable()) reader_.join();
        std::lock_guard<std::mutex> lk(sendMu_);
        if (st_) {
            pigeon_stream_free(st_);
            st_ = nullptr;
        }
    }

private:
    void markClosed() {
        // sendMu_ held.
        if (!closed_) {
            closed_ = true;
            pigeon_stream_reset(st_);
        }
    }

    // Hand a message to the tap if its magic matches (ge 🎯T218 audio).
    bool tapped(const std::vector<uint8_t>& msg) {
        if (msg.size() < 8) return false;
        uint32_t magic = 0;
        std::memcpy(&magic, msg.data(), sizeof(magic));
        std::lock_guard<std::mutex> lk(tapMu_);
        if (!tap_ || magic != tapMagic_) return false;
        tap_(reinterpret_cast<const char*>(msg.data()), msg.size());
        return true;
    }

    void readLoop() {
        std::vector<uint8_t> buf(kRecvBuf);
        std::vector<uint8_t> msg;
        uint64_t n = 0;
        for (;;) {
            int rv = 0;
            if (!recvFragmented(st_, buf, msg, rv)) {
                SPDLOG_INFO("pigeon wire/{}: ended after {} messages ({})", name_, n,
                            errName(rv));
                break;
            }
            ++n;
            if (tapped(msg)) continue;
            {
                std::lock_guard<std::mutex> lk(mu_);
                queue_.emplace_back(msg.begin(), msg.end());
                arrivals_.push_back(static_cast<uint64_t>(  // 🎯T220
                    std::chrono::duration_cast<std::chrono::microseconds>(
                        std::chrono::steady_clock::now().time_since_epoch()).count()));
            }
            cv_.notify_all();
        }
        {
            std::lock_guard<std::mutex> lk(mu_);
            readerDone_ = true;
        }
        cv_.notify_all();
    }

    pigeon_stream* st_;
    std::string name_;
    std::thread reader_;
    std::mutex tapMu_;
    uint32_t tapMagic_ = 0;
    std::function<void(const char*, size_t)> tap_;
    std::mutex sendMu_;
    std::atomic<bool> closed_{false};
    mutable std::mutex mu_;
    std::condition_variable cv_;
    std::deque<std::vector<uint8_t>> queue_;
    std::deque<uint64_t> arrivals_;  // 🎯T220 reader-thread arrival per message
    uint64_t lastArrivalUs_ = 0;     // of the message recvBinary last returned
    bool readerDone_ = false;
};

} // namespace

struct PigeonLink::Impl {
    Config cfg;

    mutable std::mutex mu;
    pigeon_keypair identity{};
    bool haveIdentity = false;
    pigeon_pairing_record record{};
    bool haveRecord = false;

    std::atomic<State> state{State::Unbound};
    pigeon_connection* conn = nullptr;
    pigeon_stream* catalogStream = nullptr;
    std::thread catalogThread;
    std::vector<Server> servers;
    uint64_t generation = 0;
    std::vector<std::weak_ptr<PigeonWire>> wires;

    // The live session is on the relay because the local-network permission
    // was missing at connect (Android 17+); lanAccess caches the permission
    // as last polled.
    std::atomic<bool> lanHeldForPermission{false};
    // 🎯T270: a connect whose LAN attempt outlived kLanConnectDeadline is
    // still blocked (lanDialStuck); the live session went to the relay alone
    // because of it (lanHeldForStuckDial); the blocked attempt has since
    // returned on the LAN path (lanDialReachedLan).
    std::atomic<bool> lanDialStuck{false};
    std::atomic<bool> lanHeldForStuckDial{false};
    std::atomic<bool> lanDialReachedLan{false};
    mutable std::mutex lanMu;
    mutable localnet::Access lanAccess = localnet::Access::Granted;
    mutable std::chrono::steady_clock::time_point lanPolledAt{};

    localnet::Access polledLanAccess() const {
        std::lock_guard<std::mutex> lk(lanMu);
        const auto now = std::chrono::steady_clock::now();
        if (now - lanPolledAt >= kLanPermissionPoll) {
            const localnet::Access was = lanAccess;
            lanAccess = localnet::access();
            lanPolledAt = now;
            // Say so when the prompt is answered with no: the session stays
            // on the relay until a later connect finds the permission held.
            if (lanHeldForPermission && lanAccess != was &&
                lanAccess != localnet::Access::Granted && lanAccess != localnet::Access::Pending) {
                SPDLOG_INFO("pigeon: path relay: LAN upgrade needs local-network permission ({})",
                            localnet::describe(lanAccess));
            }
        }
        return lanAccess;
    }

    ~Impl() {
        pigeon_secure_zero(&identity, sizeof(identity));
        pigeon_pairing_record_wipe(&record);
    }

    bool loadOrCreateIdentity() {
        std::vector<uint8_t> priv;
        if (secret::load(kIdentityKey, priv) && priv.size() == 32 &&
            pigeon_keypair_from_private(&identity, priv.data()) == 0) {
            pigeon_secure_zero(priv.data(), priv.size());
            haveIdentity = true;
            return true;
        }
        if (pigeon_generate_keypair(&identity) != 0) return false;
        priv.assign(identity.private_key, identity.private_key + 32);
        const bool ok = secret::save(kIdentityKey, priv);
        pigeon_secure_zero(priv.data(), priv.size());
        if (!ok) {
            SPDLOG_ERROR("pigeon: could not store the player identity ({})", secret::describe());
            return false;
        }
        char id[PIGEON_INSTANCE_ID_LEN + 1] = {};
        pigeon_instance_id_from_public_key(identity.public_key, id, sizeof(id));
        SPDLOG_INFO("pigeon: new player identity {} stored in {}", id, secret::describe());
        haveIdentity = true;
        return true;
    }

    void loadBinding() {
        std::vector<uint8_t> enc;
        if (!secret::load(kBindingKey, enc)) return;
        if (pigeon_pairing_record_decode(enc.data(), enc.size(), identity.public_key, &record) ==
            0) {
            haveRecord = true;
            state = State::Disconnected;
            SPDLOG_INFO("pigeon: bound to spyder {} via {}", record.peer_instance_id,
                        record.relay_url);
        } else {
            SPDLOG_WARN("pigeon: stored binding does not decode for this identity; ignoring it");
        }
    }

    pigeon_tls_config tls() const {
        pigeon_tls_config t{};
        if (!cfg.caFile.empty()) t.ca_file = cfg.caFile.c_str();
        t.insecure_skip_verify = cfg.insecureSkipVerify;
        return t;
    }

    bool dialAddr(const std::string& relayURL, std::string& host, std::string& port) const {
        if (!cfg.relayOverride.empty()) return splitHostPort(cfg.relayOverride, host, port);
        return splitRelayURL(relayURL, host, port);
    }

    void catalogLoop() {
        std::vector<uint8_t> buf(kRecvBuf);
        std::vector<uint8_t> msg;
        for (;;) {
            // Each catalog message is one pigeon message of raw JSON (only
            // wire/ streams are fragment-framed). A leading flags byte (0x00
            // or 0x01, never '{') is tolerated and stripped.
            const int rv = pigeon_stream_recv(catalogStream, buf.data(), buf.size());
            if (rv < 0) {
                SPDLOG_WARN("pigeon: catalog stream ended ({}); session is down", errName(rv));
                break;
            }
            msg.assign(buf.begin(), buf.begin() + rv);
            if (!msg.empty() && (msg[0] == 0x00 || msg[0] == kFlagFinal)) msg.erase(msg.begin());
            std::vector<Server> next;
            try {
                auto j = nlohmann::json::parse(msg.begin(), msg.end());
                for (const auto& s : j.value("servers", nlohmann::json::array())) {
                    Server e;
                    e.name = s.value("name", "");
                    if (auto o = s.find("orientation"); o != s.end()) {
                        if (o->is_string()) e.orientation = o->get<std::string>();
                        else if (o->is_number()) e.orientation = std::to_string(o->get<int>());
                    }
                    for (const auto& t : s.value("transports", nlohmann::json::array()))
                        if (t.is_string()) e.transports.push_back(t.get<std::string>());
                    if (!e.name.empty()) next.push_back(std::move(e));
                }
            } catch (const std::exception& ex) {
                SPDLOG_WARN("pigeon: bad catalog message ({} bytes): {}", msg.size(), ex.what());
                continue;
            }
            std::string names;
            for (const auto& e : next) names += (names.empty() ? "" : ", ") + e.name;
            SPDLOG_INFO("pigeon: catalog: {} server(s) [{}]", next.size(), names);
            std::lock_guard<std::mutex> lk(mu);
            servers = std::move(next);
            ++generation;
        }
        state = State::Disconnected;
    }
};

PigeonLink::PigeonLink(Config cfg) : i_(std::make_shared<Impl>()) {
    i_->cfg = std::move(cfg);
    if (i_->loadOrCreateIdentity()) i_->loadBinding();
}

PigeonLink::~PigeonLink() { disconnect(); }

bool PigeonLink::bound() const {
    std::lock_guard<std::mutex> lk(i_->mu);
    return i_->haveRecord;
}

std::string PigeonLink::peerInstanceID() const {
    std::lock_guard<std::mutex> lk(i_->mu);
    return i_->haveRecord ? i_->record.peer_instance_id : "";
}

void PigeonLink::forget() {
    disconnect();
    std::lock_guard<std::mutex> lk(i_->mu);
    secret::erase(kBindingKey);
    pigeon_pairing_record_wipe(&i_->record);
    i_->haveRecord = false;
    i_->state = State::Unbound;
    SPDLOG_INFO("pigeon: binding forgotten");
}

bool PigeonLink::pair(const std::string& tokenText,
                      const std::function<bool(const std::string&)>& confirm,
                      std::string* error) {
    auto fail = [&](const std::string& why) {
        SPDLOG_ERROR("pigeon: pairing failed: {}", why);
        if (error) *error = why;
        i_->state = bound() ? State::Disconnected : State::Unbound;
        return false;
    };
    if (!i_->haveIdentity) return fail("no player identity");

    std::string text;
    for (char c : tokenText)
        if (!std::isspace(static_cast<unsigned char>(c))) text += c;
    pigeon_pairing_token* token = nullptr;
    if (int rv = pigeon_pairing_token_decode_text(text.data(), text.size(), &token); rv != 0)
        return fail(std::string("token does not decode: ") + errName(rv));
    std::unique_ptr<pigeon_pairing_token, void (*)(pigeon_pairing_token*)> tokenGuard(
        token, pigeon_pairing_token_free);

    const std::string relayURL = pigeon_pairing_token_relay_url(token);
    const std::string instance = pigeon_pairing_token_relay_instance_id(token);
    std::string host, port;
    if (!i_->dialAddr(relayURL, host, port)) return fail("bad relay URL " + relayURL);
    i_->state = State::Pairing;
    SPDLOG_INFO("pigeon: pairing via {}:{} (relay {}, pairing instance {})", host, port,
                relayURL, instance);

    auto tr = std::make_unique<pigeon_ngtcp2_transport>();
    std::memset(tr.get(), 0, sizeof(*tr));
    pigeon_ngtcp2_config ncfg{};
    ncfg.host = host.c_str();
    ncfg.port = port.c_str();
    ncfg.instance_id = instance.c_str();
    ncfg.tls = i_->tls();
    ncfg.role = PIGEON_ROLE_CONNECT;
    if (pigeon_ngtcp2_transport_init(tr.get(), &ncfg) != 0)
        return fail(std::string("relay dial: ") + tr->last_error);

    pigeon_noise_static_key key;
    pigeon_noise_static_key_from_keypair(&key, &i_->identity);
    pigeon_pairing_args pa{};
    pa.token = token;
    pa.identity = &key;
    pa.transport = pigeon_ngtcp2_as_transport(tr.get());
    pa.primary = pigeon_ngtcp2_transport_primary_handle(tr.get());
    pigeon_pairing* p = nullptr;
    int rv = pigeon_pairing_initiator_new(&pa, &p);
    if (rv == 0) rv = pigeon_pairing_handshake(p);
    char code[PIGEON_PAIRING_CODE_LEN + 1] = {};
    if (rv == 0) rv = pigeon_pairing_code(p, code);
    pigeon_pairing_record rec{};
    bool accepted = false;
    if (rv == 0) {
        SPDLOG_INFO("pigeon: confirmation code {}", code);
        accepted = confirm(code);
        SPDLOG_INFO("pigeon: this side {} the code", accepted ? "accepted" : "rejected");
        rv = pigeon_pairing_finish(p, accepted, &rec);
    }
    pigeon_pairing_free(p);
    pigeon_ngtcp2_transport_close(tr.get());
    if (rv != 0) return fail(std::string("ceremony: ") + errName(rv));

    uint8_t enc[PIGEON_PAIRING_RECORD_MAX_LEN];
    size_t encLen = 0;
    if (pigeon_pairing_record_encode(&rec, enc, sizeof(enc), &encLen) != 0) {
        pigeon_pairing_record_wipe(&rec);
        return fail("record does not encode");
    }
    const bool saved = secret::save(kBindingKey, std::vector<uint8_t>(enc, enc + encLen));
    pigeon_secure_zero(enc, sizeof(enc));
    if (!saved) {
        pigeon_pairing_record_wipe(&rec);
        return fail("could not store the binding in " + secret::describe());
    }
    disconnect();
    {
        std::lock_guard<std::mutex> lk(i_->mu);
        pigeon_pairing_record_wipe(&i_->record);
        i_->record = rec;
        i_->haveRecord = true;
    }
    pigeon_pairing_record_wipe(&rec);
    i_->state = State::Disconnected;
    SPDLOG_INFO("pigeon: paired with spyder {}; binding stored in {}", peerInstanceID(),
                secret::describe());
    return true;
}

namespace {

// What one pigeon_connect needs, owned, so an abandoned call (🎯T270) can
// outlive PigeonLink::connect's frame.
struct ConnectJob {
    std::string host, port;
    pigeon_keypair identity{};
    pigeon_pairing_record rec{};
    pigeon_tls_config tls{};
    int lanWaitMs = 0;
    ~ConnectJob() {
        pigeon_secure_zero(&identity, sizeof(identity));
        pigeon_pairing_record_wipe(&rec);
    }
};

struct ConnectResult {
    int rv = -1;
    pigeon_connection* conn = nullptr;
};

ConnectResult runConnect(const ConnectJob& job) {
    pigeon_connect_args ca{};
    ca.relay_host = job.host.c_str();
    ca.relay_port = job.port.c_str();
    ca.identity = &job.identity;
    ca.record = &job.rec;
    ca.tls = job.tls;
    ca.lan_wait_ms = job.lanWaitMs;
    ca.lan_timeout_ms = kLanTimeoutMs;
    ConnectResult r;
    r.rv = pigeon_connect(&ca, &r.conn);
    if (r.rv != 0) r.conn = nullptr;
    return r;
}

void closeConnection(pigeon_connection* conn) {
    if (!conn) return;
    pigeon_session_close(pigeon_connect_session(conn));
    pigeon_connect_close(conn);
}

} // namespace

bool PigeonLink::connect(std::string* error) {
    disconnect();
    auto job = std::make_shared<ConnectJob>();
    {
        std::lock_guard<std::mutex> lk(i_->mu);
        if (!i_->haveRecord) {
            if (error) *error = "not bound";
            return false;
        }
        job->rec = i_->record;
        job->identity = i_->identity;
    }
    if (!i_->dialAddr(job->rec.relay_url, job->host, job->port)) {
        if (error) *error = std::string("bad relay URL ") + job->rec.relay_url;
        return false;
    }
    job->tls = i_->tls();
    i_->state = State::Connecting;
    SPDLOG_INFO("pigeon: connecting to spyder {} via {}:{}", job->rec.peer_instance_id, job->host,
                job->port);

    // Without the local-network permission the LAN dial cannot send (EPERM,
    // "send failed"), so skip it and stay on the relay; the picker
    // reconnects for the LAN path once the permission is granted. The same
    // holds while an earlier LAN attempt is still blocked (🎯T270).
    const localnet::Access lan = localnet::access();
    const bool lanDialStuck = i_->lanDialStuck;
    const bool tryLan = i_->cfg.lan && lan == localnet::Access::Granted && !lanDialStuck;
    job->lanWaitMs = tryLan ? kLanWaitMs : 0;

    ConnectResult res;
    bool heldForStuckDial = lanDialStuck && i_->cfg.lan;
    if (tryLan) {
        // Marked stuck before the call: once abandoned, the attempt may
        // return (and clear these) before callWithDeadline does.
        i_->lanDialReachedLan = false;
        i_->lanDialStuck = true;
        auto impl = i_;
        auto r = callWithDeadline<ConnectResult>(
            [job] { return runConnect(*job); }, kLanConnectDeadline,
            [impl, job](ConnectResult late) {
                // The abandoned attempt returned: the prompt was answered
                // (or the dial failed). Its session is surplus; close it.
                const bool onLan = late.conn && pigeon_connect_using_lan(late.conn);
                SPDLOG_INFO("pigeon: the abandoned LAN attempt returned ({}; {}); closing it",
                            late.conn ? pigeon_connect_lan_status(late.conn) : "no session",
                            onLan ? "the LAN path works now" : "no LAN path");
                closeConnection(late.conn);
                impl->lanDialReachedLan = onLan;
                impl->lanDialStuck = false;
            });
        if (r) {
            i_->lanDialStuck = false;
            res = *r;
        } else {
            heldForStuckDial = true;
            SPDLOG_WARN("pigeon: connect with the LAN path did not finish in {} ms (an unanswered "
                        "iOS Local Network prompt blocks the LAN dial); connecting over the "
                        "relay alone",
                        kLanConnectDeadline.count());
            auto relayOnly = std::make_shared<ConnectJob>();
            relayOnly->host = job->host;
            relayOnly->port = job->port;
            relayOnly->identity = job->identity;
            relayOnly->rec = job->rec;
            relayOnly->tls = job->tls;
            res = runConnect(*relayOnly);
        }
    } else {
        res = runConnect(*job);
    }
    const int rv = res.rv;
    pigeon_connection* conn = res.conn;
    if (rv != 0) {
        i_->state = State::Disconnected;
        if (error) *error = std::string("connect: ") + errName(rv);
        SPDLOG_WARN("pigeon: connect failed ({})", errName(rv));
        return false;
    }
    pigeon_stream* cat = nullptr;
    if (pigeon_session_open_stream(pigeon_connect_session(conn), kCatalogStream, &cat) != 0) {
        pigeon_connect_close(conn);
        i_->state = State::Disconnected;
        if (error) *error = "open catalog stream failed";
        return false;
    }
    {
        std::lock_guard<std::mutex> lk(i_->mu);
        i_->conn = conn;
        i_->catalogStream = cat;
        i_->servers.clear();
        ++i_->generation;
    }
    {
        std::lock_guard<std::mutex> lk(i_->lanMu);
        i_->lanAccess = lan;
        i_->lanPolledAt = std::chrono::steady_clock::now();
    }
    i_->lanHeldForPermission = i_->cfg.lan && lan != localnet::Access::Granted;
    i_->lanHeldForStuckDial = heldForStuckDial;
    i_->state = State::Connected;
    if (!i_->cfg.lan) {
        SPDLOG_INFO("pigeon: session up; catalog stream open; path relay: LAN path off");
    } else if (heldForStuckDial) {
        SPDLOG_INFO("pigeon: session up; catalog stream open; path relay: a LAN attempt is "
                    "blocked (local-network prompt unanswered?)");
    } else if (lan == localnet::Access::Granted) {
        SPDLOG_INFO("pigeon: session up; catalog stream open; path {}",
                    pigeon_connect_lan_status(conn));
    } else {
        SPDLOG_INFO("pigeon: session up; catalog stream open; path relay: LAN upgrade needs "
                    "local-network permission ({})",
                    localnet::describe(lan));
    }
    auto impl = i_;
    i_->catalogThread = std::thread([impl] { impl->catalogLoop(); });
    return true;
}

void PigeonLink::disconnect() {
    std::vector<std::shared_ptr<PigeonWire>> wires;
    {
        std::lock_guard<std::mutex> lk(i_->mu);
        for (auto& w : i_->wires)
            if (auto s = w.lock()) wires.push_back(std::move(s));
        i_->wires.clear();
    }
    for (auto& w : wires) w->close();
    // The player closes the catalog stream to stop it; the reset after that
    // only wakes our own blocked reader.
    if (i_->catalogStream) {
        pigeon_stream_close_write(i_->catalogStream);
        pigeon_stream_reset(i_->catalogStream);
    }
    if (i_->catalogThread.joinable()) i_->catalogThread.join();
    std::lock_guard<std::mutex> lk(i_->mu);
    if (i_->catalogStream) {
        pigeon_stream_free(i_->catalogStream);
        i_->catalogStream = nullptr;
    }
    if (i_->conn) {
        // Close record first so the daemon sees a clean end, not a lost session.
        pigeon_session_close(pigeon_connect_session(i_->conn));
        pigeon_connect_close(i_->conn);
        i_->conn = nullptr;
        SPDLOG_INFO("pigeon: session closed");
    }
    if (i_->state == State::Connected || i_->state == State::Connecting)
        i_->state = State::Disconnected;
    i_->lanHeldForPermission = false;
    i_->lanHeldForStuckDial = false;
}

PigeonLink::State PigeonLink::state() const { return i_->state; }

bool PigeonLink::lanAwaitsPermission() const {
    if (i_->state != State::Connected) return false;
    if (i_->lanHeldForStuckDial && i_->lanDialStuck) return true;
    return i_->lanHeldForPermission && i_->polledLanAccess() == localnet::Access::Pending;
}

bool PigeonLink::lanUpgradeReady() const {
    if (i_->state != State::Connected) return false;
    if (i_->lanHeldForStuckDial && !i_->lanDialStuck && i_->lanDialReachedLan) return true;
    return i_->lanHeldForPermission && i_->polledLanAccess() == localnet::Access::Granted;
}

std::vector<PigeonLink::Server> PigeonLink::catalog(uint64_t* generation) const {
    std::lock_guard<std::mutex> lk(i_->mu);
    if (generation) *generation = i_->generation;
    return i_->servers;
}

std::shared_ptr<WsConnection> PigeonLink::openWire(const std::string& serverName) {
    std::lock_guard<std::mutex> lk(i_->mu);
    if (!i_->conn || i_->state != State::Connected) return nullptr;
    const std::string name = kWirePrefix + serverName;
    pigeon_stream* st = nullptr;
    if (int rv = pigeon_session_open_stream(pigeon_connect_session(i_->conn), name.c_str(), &st);
        rv != 0) {
        SPDLOG_ERROR("pigeon: open {} failed ({})", name, errName(rv));
        return nullptr;
    }
    SPDLOG_INFO("pigeon: opened {}", name);
    auto w = std::make_shared<PigeonWire>(st, serverName);
    i_->wires.push_back(w);
    return w;
}

} // namespace spyder
