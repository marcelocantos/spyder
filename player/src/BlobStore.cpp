// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Durable content-addressed blob cache (🎯T128.5 / ge 🎯T204.9). See
// <player/BlobStore.h> for the contract.

#include <player/BlobStore.h>

#include <SDL3/SDL_filesystem.h>
#include <SDL3/SDL_stdinc.h>
#include <lz4.h>
#include <spdlog/spdlog.h>

#include <algorithm>
#include <chrono>
#include <condition_variable>
#include <cstdlib>
#include <cstring>
#include <deque>
#include <filesystem>
#include <fstream>
#include <mutex>
#include <thread>
#include <unordered_map>

#include <unistd.h>

#if defined(__APPLE__)
#include <TargetConditionals.h>
#endif

namespace spyder {
namespace fs = std::filesystem;

namespace {

constexpr uint64_t kMiB = 1024ull * 1024ull;
// Sized from yourworld2 (🎯T204.9, 2026-12-03): ~2.9 GB of raw assets per
// desktop session, ~1.9 GB as stored (LZ4). 1 GB evicted the cubemap within
// the first session; 4 GB keeps a whole session's assets.
constexpr uint64_t kDesktopBudgetBytes = 4096ull * kMiB;
constexpr uint64_t kMobileBudgetBytes = 512ull * kMiB;
// Writes queued beyond this are dropped (the blob simply is not cached), so
// a cold flood cannot hold unbounded body copies in memory.
constexpr uint64_t kMaxPendingBytes = 256ull * kMiB;
constexpr const char* kBlobSuffix = ".blob";

// File = 24-byte header + body:
//   u32 magic "SPB2" | u8 encoding | u8[3] 0 | u64 rawSize | u64 checksum(raw)
// The body is an LZ4 block when that is smaller, else raw. The checksum
// guards against disk corruption at ~10 GB/s; re-running the 128-bit FNV
// content hash on load ran at 0.77 GB/s and cost ~4 s for yourworld2's 3 GB.
constexpr uint32_t kFileMagic = 0x32425053;  // "SPB2"
constexpr uint8_t kEncRaw = 0;
constexpr uint8_t kEncLz4 = 1;
constexpr size_t kHeaderBytes = 24;

// XXH64-style four-lane 64-bit checksum (not a content address: only detects
// a file that changed after it was written).
uint64_t checksum64(const uint8_t* p, size_t n) {
    constexpr uint64_t P1 = 0x9E3779B185EBCA87ull;
    constexpr uint64_t P2 = 0xC2B2AE3D27D4EB4Full;
    constexpr uint64_t P3 = 0x165667B19E3779F9ull;
    auto rotl = [](uint64_t x, int r) { return (x << r) | (x >> (64 - r)); };
    auto round = [&](uint64_t acc, uint64_t w) { return rotl(acc + w * P2, 31) * P1; };
    uint64_t a = P1 + P2, b = P2, c = 0, d = 0 - P1;
    size_t i = 0;
    for (; i + 32 <= n; i += 32) {
        uint64_t w[4];
        std::memcpy(w, p + i, 32);
        a = round(a, w[0]);
        b = round(b, w[1]);
        c = round(c, w[2]);
        d = round(d, w[3]);
    }
    uint64_t h = rotl(a, 1) + rotl(b, 7) + rotl(c, 12) + rotl(d, 18) + n;
    for (; i < n; ++i) h = rotl(h ^ (p[i] * P3), 11) * P1;
    h ^= h >> 33;
    h *= P2;
    h ^= h >> 29;
    return h;
}

// Writes the header into out[0..24), growing `out` only if it is shorter.
void putHeader(std::vector<uint8_t>& out, uint8_t enc, const std::vector<uint8_t>& raw) {
    if (out.size() < kHeaderBytes) out.resize(kHeaderBytes);
    const uint64_t rawSize = raw.size();
    const uint64_t check = checksum64(raw.data(), raw.size());
    std::memcpy(out.data(), &kFileMagic, 4);
    out[4] = enc;
    out[5] = out[6] = out[7] = 0;
    std::memcpy(out.data() + 8, &rawSize, 8);
    std::memcpy(out.data() + 16, &check, 8);
}

// Encode a body for disk: LZ4 when it saves at least 1/32.
std::vector<uint8_t> encodeFile(const std::vector<uint8_t>& raw) {
    std::vector<uint8_t> out;
    if (raw.size() < static_cast<size_t>(LZ4_MAX_INPUT_SIZE)) {
        const int bound = LZ4_compressBound(static_cast<int>(raw.size()));
        out.resize(kHeaderBytes + static_cast<size_t>(bound));
        const int n = LZ4_compress_default(
            reinterpret_cast<const char*>(raw.data()),
            reinterpret_cast<char*>(out.data() + kHeaderBytes),
            static_cast<int>(raw.size()), bound);
        if (n > 0 && static_cast<size_t>(n) < raw.size() - raw.size() / 32) {
            out.resize(kHeaderBytes + static_cast<size_t>(n));
            putHeader(out, kEncLz4, raw);
            return out;
        }
    }
    out.clear();
    putHeader(out, kEncRaw, raw);
    out.insert(out.end(), raw.begin(), raw.end());
    return out;
}

bool decodeFile(const std::vector<uint8_t>& file, std::vector<uint8_t>& raw) {
    if (file.size() < kHeaderBytes) return false;
    uint32_t magic = 0;
    uint64_t rawSize = 0, check = 0;
    std::memcpy(&magic, file.data(), 4);
    std::memcpy(&rawSize, file.data() + 8, 8);
    std::memcpy(&check, file.data() + 16, 8);
    if (magic != kFileMagic || rawSize > (uint64_t(1) << 32)) return false;
    const uint8_t* body = file.data() + kHeaderBytes;
    const size_t bodyLen = file.size() - kHeaderBytes;
    if (file[4] == kEncRaw) {
        if (bodyLen != rawSize) return false;
        raw.assign(body, body + bodyLen);
    } else if (file[4] == kEncLz4) {
        raw.resize(rawSize);
        const int got = LZ4_decompress_safe(reinterpret_cast<const char*>(body),
                                            reinterpret_cast<char*>(raw.data()),
                                            static_cast<int>(bodyLen),
                                            static_cast<int>(rawSize));
        if (got < 0 || static_cast<uint64_t>(got) != rawSize) return false;
    } else {
        return false;
    }
    return checksum64(raw.data(), raw.size()) == check;
}

std::string keyOf(const cmdstream::Hash& h) {
    return std::string(reinterpret_cast<const char*>(h.data()), h.size());
}

bool hashFromHex(const std::string& hex, cmdstream::Hash& out) {
    if (hex.size() != 32) return false;
    auto nib = [](char c) -> int {
        if (c >= '0' && c <= '9') return c - '0';
        if (c >= 'a' && c <= 'f') return c - 'a' + 10;
        return -1;
    };
    for (size_t i = 0; i < 16; ++i) {
        const int hi = nib(hex[i * 2]);
        const int lo = nib(hex[i * 2 + 1]);
        if (hi < 0 || lo < 0) return false;
        out[i] = static_cast<uint8_t>((hi << 4) | lo);
    }
    return true;
}

int64_t nowTicks() {
    return std::chrono::duration_cast<std::chrono::nanoseconds>(
               fs::file_time_type::clock::now().time_since_epoch())
        .count();
}

} // namespace

struct DiskBlobStore::M {
    struct Entry {
        uint64_t size = 0;
        int64_t lastUse = 0;     // file_time_type ticks (ns)
        bool pinned = false;     // advertised this session
        bool touched = false;    // mtime refreshed this session
    };
    struct Job {
        cmdstream::Hash h{};
        std::vector<uint8_t> bytes;  // raw body; becomes the file image
        uint64_t rawSize = 0;
        bool touchOnly = false;
    };

    std::string dir;
    uint64_t budget = 0;

    mutable std::mutex mu;
    std::condition_variable cv;
    std::condition_variable idleCv;
    std::unordered_map<std::string, Entry> entries;
    std::unordered_map<std::string, bool> pendingWrites;
    std::deque<Job> jobs;
    uint64_t total = 0;
    uint64_t pendingBytes = 0;
    bool busy = false;
    bool stopping = false;
    bool droppedLogged = false;
    std::thread worker;

    fs::path pathOf(const cmdstream::Hash& h) const {
        const std::string hex = cmdstream::hashHex(h);
        return fs::path(dir) / hex.substr(0, 2) / (hex + kBlobSuffix);
    }

    // Caller holds mu. Remove least-recently-used unpinned entries until the
    // budget holds (or only pinned entries remain).
    void evictLocked() {
        if (total <= budget) return;
        std::vector<std::pair<int64_t, std::string>> order;
        order.reserve(entries.size());
        for (const auto& [k, e] : entries)
            if (!e.pinned) order.emplace_back(e.lastUse, k);
        std::sort(order.begin(), order.end());
        size_t evicted = 0;
        uint64_t freed = 0;
        for (const auto& [use, k] : order) {
            if (total <= budget) break;
            auto it = entries.find(k);
            if (it == entries.end()) continue;
            cmdstream::Hash h;
            std::memcpy(h.data(), k.data(), 16);
            std::error_code ec;
            fs::remove(pathOf(h), ec);
            total -= it->second.size;
            freed += it->second.size;
            entries.erase(it);
            ++evicted;
        }
        if (evicted)
            SPDLOG_INFO("BlobStore: evicted {} blob(s), {} MB (now {} MB / {} MB)",
                        evicted, freed / kMiB, total / kMiB, budget / kMiB);
    }

    void run() {
        std::unique_lock<std::mutex> lk(mu);
        for (;;) {
            cv.wait(lk, [&] { return stopping || !jobs.empty(); });
            if (jobs.empty()) {
                if (stopping) return;
                continue;
            }
            Job job = std::move(jobs.front());
            jobs.pop_front();
            busy = true;
            lk.unlock();

            const fs::path path = pathOf(job.h);
            std::error_code ec;
            bool wrote = false;
            if (job.touchOnly) {
                fs::last_write_time(path, fs::file_time_type::clock::now(), ec);
            } else {
                job.bytes = encodeFile(job.bytes);  // off the decode thread
                fs::create_directories(path.parent_path(), ec);
                // Unique per process: two glasses on one machine share the dir.
                const fs::path tmp = path.string() + "." + std::to_string(::getpid()) + ".tmp";
                {
                    std::ofstream f(tmp, std::ios::binary | std::ios::trunc);
                    if (f) {
                        f.write(reinterpret_cast<const char*>(job.bytes.data()),
                                static_cast<std::streamsize>(job.bytes.size()));
                        wrote = f.good();
                    }
                }
                if (wrote) {
                    fs::rename(tmp, path, ec);
                    wrote = !ec;
                }
                if (!wrote) {
                    fs::remove(tmp, ec);
                    SPDLOG_WARN("BlobStore: write {} failed", path.string());
                }
            }

            lk.lock();
            busy = false;
            if (!job.touchOnly) {
                const std::string k = keyOf(job.h);
                pendingWrites.erase(k);
                pendingBytes -= job.rawSize;
                if (wrote && entries.find(k) == entries.end()) {
                    entries[k] = Entry{job.bytes.size(), nowTicks(), false, true};
                    total += job.bytes.size();
                    evictLocked();
                }
            }
            if (jobs.empty()) idleCv.notify_all();
        }
    }
};

DiskBlobStore::DiskBlobStore() : m(std::make_unique<M>()) {}

DiskBlobStore::~DiskBlobStore() {
    {
        std::lock_guard<std::mutex> lk(m->mu);
        m->stopping = true;
    }
    m->cv.notify_all();
    if (m->worker.joinable()) m->worker.join();
}

std::unique_ptr<DiskBlobStore> DiskBlobStore::open(const std::string& dir,
                                                   uint64_t budgetBytes) {
    std::error_code ec;
    fs::create_directories(dir, ec);
    if (ec || !fs::is_directory(dir, ec)) {
        SPDLOG_WARN("BlobStore: cannot create {}: {}", dir, ec.message());
        return nullptr;
    }
    std::unique_ptr<DiskBlobStore> s(new DiskBlobStore());
    s->m->dir = dir;
    s->m->budget = budgetBytes;

    const auto t0 = std::chrono::steady_clock::now();
    size_t stale = 0;
    for (auto it = fs::recursive_directory_iterator(dir, ec);
         !ec && it != fs::recursive_directory_iterator(); it.increment(ec)) {
        if (!it->is_regular_file(ec)) continue;
        const fs::path p = it->path();
        if (p.extension() == ".tmp") {  // interrupted write
            fs::remove(p, ec);
            ++stale;
            continue;
        }
        if (p.extension() != kBlobSuffix) continue;
        cmdstream::Hash h{};
        if (!hashFromHex(p.stem().string(), h)) continue;
        const uint64_t size = it->file_size(ec);
        if (ec) continue;
        const auto mtime = it->last_write_time(ec);
        if (ec) continue;
        M::Entry e;
        e.size = size;
        e.lastUse = std::chrono::duration_cast<std::chrono::nanoseconds>(
                        mtime.time_since_epoch()).count();
        s->m->entries[keyOf(h)] = e;
        s->m->total += size;
    }
    {
        std::lock_guard<std::mutex> lk(s->m->mu);
        s->m->evictLocked();
    }
    const auto ms = std::chrono::duration_cast<std::chrono::milliseconds>(
                        std::chrono::steady_clock::now() - t0).count();
    SPDLOG_INFO("BlobStore: {} — {} blob(s), {} MB of {} MB budget (scan {} ms{})",
                dir, s->m->entries.size(), s->m->total / kMiB, budgetBytes / kMiB, ms,
                stale ? fmt::format(", removed {} partial write(s)", stale) : "");
    s->m->worker = std::thread([raw = s->m.get()] { raw->run(); });
    return s;
}

std::unique_ptr<DiskBlobStore> DiskBlobStore::openDefault() {
#ifdef __EMSCRIPTEN__
    return nullptr;  // browser glass: no durable blob store (yet)
#else
    uint64_t budget = kDesktopBudgetBytes;
#if defined(__ANDROID__) || (defined(__APPLE__) && TARGET_OS_IPHONE)
    budget = kMobileBudgetBytes;
#endif
    if (const char* mb = std::getenv("SPYDER_BLOB_CACHE_MB"); mb && *mb) {
        const long long v = std::atoll(mb);
        if (v <= 0) {
            SPDLOG_INFO("BlobStore: disabled (SPYDER_BLOB_CACHE_MB={})", mb);
            return nullptr;
        }
        budget = static_cast<uint64_t>(v) * kMiB;
    }
    std::string dir;
    if (const char* d = std::getenv("SPYDER_BLOB_CACHE_DIR"); d && *d) {
        dir = d;
    } else if (char* pref = SDL_GetPrefPath("squz", "spyder-player")) {
        dir = std::string(pref) + "blobs";
        SDL_free(pref);
    } else {
        SPDLOG_WARN("BlobStore: no pref path ({}) — durable cache off", SDL_GetError());
        return nullptr;
    }
    return open(dir, budget);
#endif
}

bool DiskBlobStore::load(const cmdstream::Hash& h, std::vector<uint8_t>& out) {
    const std::string k = keyOf(h);
    uint64_t size = 0;
    {
        std::lock_guard<std::mutex> lk(m->mu);
        auto it = m->entries.find(k);
        if (it == m->entries.end()) return false;
        size = it->second.size;
    }
    const fs::path path = m->pathOf(h);
    bool ok = false;
    {
        std::vector<uint8_t> file(size);
        std::ifstream f(path, std::ios::binary);
        if (f) {
            f.read(reinterpret_cast<char*>(file.data()), static_cast<std::streamsize>(size));
            ok = f.gcount() == static_cast<std::streamsize>(size) &&
                 f.peek() == std::ifstream::traits_type::eof() && decodeFile(file, out);
        }
    }
    std::lock_guard<std::mutex> lk(m->mu);
    auto it = m->entries.find(k);
    if (!ok) {
        SPDLOG_WARN("BlobStore: {} missing or corrupt — dropping", path.string());
        std::error_code ec;
        fs::remove(path, ec);
        if (it != m->entries.end()) {
            m->total -= it->second.size;
            m->entries.erase(it);
        }
        out.clear();
        return false;
    }
    if (it != m->entries.end()) {
        it->second.lastUse = nowTicks();
        if (!it->second.touched) {
            it->second.touched = true;
            m->jobs.push_back(M::Job{h, {}, 0, true});
            m->cv.notify_one();
        }
    }
    return true;
}

void DiskBlobStore::store(const cmdstream::Hash& h, const std::vector<uint8_t>& bytes) {
    if (bytes.size() < kMinBodyBytes) return;
    const std::string k = keyOf(h);
    std::lock_guard<std::mutex> lk(m->mu);
    if (m->entries.count(k) || m->pendingWrites.count(k)) return;
    if (bytes.size() > m->budget) return;
    if (m->pendingBytes + bytes.size() > kMaxPendingBytes) {
        if (!m->droppedLogged) {
            m->droppedLogged = true;
            SPDLOG_WARN("BlobStore: write queue full ({} MB) — not caching some blobs",
                        m->pendingBytes / kMiB);
        }
        return;
    }
    m->pendingWrites[k] = true;
    m->pendingBytes += bytes.size();
    m->jobs.push_back(M::Job{h, bytes, bytes.size(), false});
    m->cv.notify_one();
}

void DiskBlobStore::touch(const cmdstream::Hash& h) {
    std::lock_guard<std::mutex> lk(m->mu);
    auto it = m->entries.find(keyOf(h));
    if (it == m->entries.end()) return;
    it->second.lastUse = nowTicks();
    if (it->second.touched) return;
    it->second.touched = true;
    m->jobs.push_back(M::Job{h, {}, 0, true});
    m->cv.notify_one();
}

std::vector<cmdstream::Hash> DiskBlobStore::inventory() {
    std::lock_guard<std::mutex> lk(m->mu);
    std::vector<std::pair<int64_t, std::string>> order;
    order.reserve(m->entries.size());
    for (auto& [k, e] : m->entries) {
        e.pinned = true;
        order.emplace_back(e.lastUse, k);
    }
    std::sort(order.begin(), order.end(), std::greater<>());
    std::vector<cmdstream::Hash> out;
    out.reserve(order.size());
    for (const auto& [use, k] : order) {
        cmdstream::Hash h;
        std::memcpy(h.data(), k.data(), 16);
        out.push_back(h);
    }
    return out;
}

void DiskBlobStore::flush() {
    std::unique_lock<std::mutex> lk(m->mu);
    m->idleCv.wait(lk, [&] { return m->jobs.empty() && !m->busy; });
}

uint64_t DiskBlobStore::totalBytes() const {
    std::lock_guard<std::mutex> lk(m->mu);
    return m->total;
}

size_t DiskBlobStore::count() const {
    std::lock_guard<std::mutex> lk(m->mu);
    return m->entries.size();
}

const std::string& DiskBlobStore::dir() const { return m->dir; }

} // namespace spyder
