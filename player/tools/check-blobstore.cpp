// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Oracle for the player's SP2S blob path (ge 🎯T204.9 / 🎯T128.5): the
// BlobEx / BlobChunkEx decoder, the durable DiskBlobStore (persistence across
// reopen, LRU budget, pinning, corruption), and the BlobRef → store → miss →
// SP2R chain. Wire bytes are built here by hand from the spec in
// <player/CmdStream.h>, independently of ge's encoder.
// Run via `make -C player check-blobstore`.

#include <player/BlobStore.h>
#include <player/CmdStream.h>
#include <wire/Protocol.h>

#include <lz4.h>

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <filesystem>
#include <fstream>
#include <string>
#include <vector>

#include <unistd.h>

using namespace spyder;
using namespace spyder::cmdstream;
namespace fs = std::filesystem;

#define CHECK(cond)                                                            \
    do {                                                                       \
        if (!(cond)) {                                                         \
            std::fprintf(stderr, "check-blobstore FAIL: %s (%s:%d)\n", #cond,    \
                         __FILE__, __LINE__);                                  \
            std::exit(1);                                                      \
        }                                                                      \
    } while (0)

namespace {

std::vector<uint8_t> runs(size_t n, uint8_t seed) {
    std::vector<uint8_t> v(n);
    for (size_t i = 0; i < n; ++i) v[i] = static_cast<uint8_t>((i / 64) * 7 + seed);
    return v;
}

std::vector<uint8_t> noise(size_t n, uint32_t seed) {
    std::vector<uint8_t> v(n);
    uint32_t x = seed * 2654435761u + 1;
    for (auto& b : v) {
        x ^= x << 13;
        x ^= x >> 17;
        x ^= x << 5;
        b = uint8_t(x);
    }
    return v;
}

void u16(std::vector<uint8_t>& v, uint16_t x) {
    v.push_back(uint8_t(x));
    v.push_back(uint8_t(x >> 8));
}
void u32(std::vector<uint8_t>& v, uint32_t x) {
    for (int i = 0; i < 4; ++i) v.push_back(uint8_t(x >> (8 * i)));
}

std::vector<uint8_t> lz4(const std::vector<uint8_t>& raw) {
    std::vector<uint8_t> out(LZ4_compressBound(int(raw.size())));
    const int n = LZ4_compress_default(reinterpret_cast<const char*>(raw.data()),
                                       reinterpret_cast<char*>(out.data()),
                                       int(raw.size()), int(out.size()));
    out.resize(size_t(n));
    return out;
}

void blobEx(std::vector<uint8_t>& p, const std::vector<uint8_t>& raw, uint8_t flags) {
    const Hash h = hashBytes(raw.data(), raw.size());
    const auto body = (flags & kBlobFlagLz4) ? lz4(raw) : raw;
    u16(p, uint16_t(Op::BlobEx));
    p.insert(p.end(), h.begin(), h.end());
    p.push_back(flags);
    u32(p, uint32_t(raw.size()));
    u32(p, uint32_t(body.size()));
    p.insert(p.end(), body.begin(), body.end());
}

void blobChunkEx(std::vector<uint8_t>& p, const Hash& h, uint32_t total,
                 const uint8_t* raw, uint32_t off, uint32_t len, uint8_t flags) {
    std::vector<uint8_t> piece(raw + off, raw + off + len);
    const auto body = (flags & kBlobFlagLz4) ? lz4(piece) : piece;
    u16(p, uint16_t(Op::BlobChunkEx));
    p.insert(p.end(), h.begin(), h.end());
    p.push_back(flags);
    u32(p, total);
    u32(p, off);
    u32(p, len);
    u32(p, uint32_t(body.size()));
    p.insert(p.end(), body.begin(), body.end());
}

void blobRef(std::vector<uint8_t>& p, const Hash& h) {
    u16(p, uint16_t(Op::BlobRef));
    p.insert(p.end(), h.begin(), h.end());
}

bool visitAll(Op op, Reader::Cursor&, void*) {
    // Ex ops must reach visitors as their legacy kinds.
    return op == Op::Blob || op == Op::BlobChunk || op == Op::BlobRef;
}

} // namespace

int main() {
    const fs::path dir = fs::temp_directory_path() /
                         ("spyder-blobstore-check-" + std::to_string(::getpid()));
    fs::remove_all(dir);

    const auto a = runs(64 * 1024, 1);
    const auto b = runs(200 * 1024, 2);
    const auto tiny = runs(100, 3);
    const Hash ha = hashBytes(a.data(), a.size());
    const Hash hb = hashBytes(b.data(), b.size());
    const Hash htiny = hashBytes(tiny.data(), tiny.size());

    // 1. BlobEx (LZ4 + persist), BlobChunkEx (mixed lz4/raw chunks), small
    //    transient blob: decode, cache contents, and what reaches the store.
    {
        auto store = DiskBlobStore::open(dir.string(), 64ull << 20);
        CHECK(store);
        Cache cache;
        cache.setStore(store.get());
        std::vector<uint8_t> p;
        blobEx(p, a, kBlobFlagLz4 | kBlobFlagPersist);
        blobChunkEx(p, hb, uint32_t(b.size()), b.data(), 0, 128 * 1024,
                    kBlobFlagLz4 | kBlobFlagPersist);
        blobChunkEx(p, hb, uint32_t(b.size()), b.data(), 128 * 1024, 72 * 1024,
                    kBlobFlagPersist);
        blobEx(p, tiny, 0);
        Reader r(&cache);
        CHECK(r.decode(p, visitAll, nullptr));
        CHECK(cache.get(ha) && *cache.get(ha) == a);
        CHECK(cache.get(hb) && *cache.get(hb) == b);
        CHECK(cache.get(htiny) && *cache.get(htiny) == tiny);
        CHECK(r.stats().fullBlobCount == 3);
        CHECK(r.stats().wireBlobBytes < r.stats().fullBlobBytes);
        store->flush();
        CHECK(store->count() == 2);  // tiny is transient (and under kMinBodyBytes)
        // Stored LZ4-compressed: well under the raw size, header included.
        CHECK(store->totalBytes() > 0);
        CHECK(store->totalBytes() < (a.size() + b.size()) / 4);

        // Corrupt LZ4 body is rejected, nothing cached.
        std::vector<uint8_t> bad;
        blobEx(bad, runs(32 * 1024, 9), kBlobFlagLz4);
        bad[19] = uint8_t(bad[19] + 1);  // rawSize no longer matches the block
        Cache c2;
        Reader r2(&c2);
        CHECK(!r2.decode(bad, visitAll, nullptr));
        CHECK(c2.size() == 0);
    }

    // 2. Reopen (new process): inventory lists both; BlobRefs resolve from
    //    disk into an empty memory cache.
    {
        auto store = DiskBlobStore::open(dir.string(), 64ull << 20);
        CHECK(store && store->count() == 2);
        auto inv = store->inventory();
        CHECK(inv.size() == 2);
        auto msgs = encodeBlobInventory(inv);
        CHECK(msgs.size() == 1);
        std::vector<Hash> parsed;
        bool fin = false;
        CHECK(parseBlobInventory(msgs[0].data(), msgs[0].size(), parsed, fin));
        CHECK(fin && parsed.size() == 2);

        Cache cache;
        cache.setStore(store.get());
        std::vector<uint8_t> p;
        blobRef(p, ha);
        blobRef(p, hb);
        Reader r(&cache);
        CHECK(r.decode(p, visitAll, nullptr));
        CHECK(r.stats().storeHits == 2);
        CHECK(*cache.get(hb) == b);
        CHECK(cache.takeMissing().empty());
    }

    // 2b. Prefetch: BlobRefs load on the cache's worker, not the decoding
    //     thread. Once prefetching() is false the decode takes the loaded
    //     body, and a hash the store lacks finishes as a miss.
    {
        auto store = DiskBlobStore::open(dir.string(), 64ull << 20);
        CHECK(store);
        Cache cache;
        cache.setStore(store.get());
        const Hash absent = hashBytes("nope", 4);
        cache.prefetch(ha);
        cache.prefetch(hb);
        cache.prefetch(absent);
        for (int i = 0; i < 2000 && (cache.prefetching(ha) || cache.prefetching(hb) ||
                                     cache.prefetching(absent)); ++i)
            usleep(1000);
        CHECK(!cache.prefetching(ha) && !cache.prefetching(hb) && !cache.prefetching(absent));
        CHECK(cache.size() == 0);  // nothing enters the memory map until decode
        std::vector<uint8_t> p;
        blobRef(p, ha);
        blobRef(p, hb);
        Reader r(&cache);
        CHECK(r.decode(p, visitAll, nullptr));
        CHECK(*cache.get(ha) == a && *cache.get(hb) == b);
        std::vector<uint8_t> q;
        blobRef(q, absent);
        Reader r2(&cache);
        CHECK(!r2.decode(q, visitAll, nullptr));  // a miss, as without prefetch
        // A prefetch of a hash already in memory does nothing.
        cache.prefetch(ha);
        CHECK(!cache.prefetching(ha));
        // ensure() during a prefetch waits for it instead of loading twice.
        Cache c3;
        c3.setStore(store.get());
        c3.prefetch(hb);
        CHECK(c3.ensure(hb) && *c3.get(hb) == b);
        CHECK(!c3.prefetching(hb));
    }

    // 3. Corrupt file on disk → load fails, file dropped, miss recorded,
    //    SP2R payload names the hash.
    {
        const std::string hex = hashHex(ha);
        const fs::path fa = dir / hex.substr(0, 2) / (hex + ".blob");
        CHECK(fs::exists(fa));
        {
            std::fstream f(fa, std::ios::in | std::ios::out | std::ios::binary);
            f.seekp(100);
            f.put('\x7f');
        }
        auto store = DiskBlobStore::open(dir.string(), 64ull << 20);
        Cache cache;
        cache.setStore(store.get());
        std::vector<uint8_t> p;
        blobRef(p, ha);
        Reader r(&cache);
        CHECK(!r.decode(p, visitAll, nullptr));
        CHECK(r.stats().cacheMisses == 1);
        CHECK(!fs::exists(fa));
        CHECK(store->count() == 1);
        auto missing = cache.takeMissing();
        CHECK(missing.size() == 1 && missing[0] == ha);
        // Resync gate: non-cold packets are skipped until a cold frame.
        CHECK(cache.awaitingResync());
        auto frame = [&](uint8_t flags) {
            std::vector<uint8_t> f;
            u16(f, uint16_t(Op::FrameBegin));
            u32(f, 9);
            f.push_back(flags);
            u16(f, 0);
            u16(f, 0);
            blobEx(f, a, kBlobFlagLz4 | kBlobFlagPersist);
            u16(f, uint16_t(Op::FrameEnd));
            return f;
        };
        auto visitFrames = [](Op op, Reader::Cursor& c, void*) -> bool {
            if (op == Op::FrameBegin) {
                (void)c.u32(); (void)c.u8(); (void)c.u16(); (void)c.u16();
                return c.ok;
            }
            return op == Op::Blob || op == Op::FrameEnd || op == Op::BlobRef;
        };
        Reader rw(&cache);
        CHECK(!rw.decode(frame(0), visitFrames, nullptr));
        CHECK(rw.stats().skippedAwaitingResync == 1);
        CHECK(!cache.get(ha));
        Reader rc(&cache);
        CHECK(rc.decode(frame(1), visitFrames, nullptr));
        CHECK(!cache.awaitingResync());
        CHECK(cache.get(ha) && *cache.get(ha) == a);
        auto sp2r = encodeBlobResend(missing);
        std::vector<Hash> lost;
        CHECK(parseBlobResend(sp2r.data(), sp2r.size(), lost));
        CHECK(lost.size() == 1 && lost[0] == ha);
    }

    // 4. LRU budget: oldest unpinned evicted first; pinned (advertised)
    //    blobs survive even over budget.
    {
        fs::remove_all(dir);
        auto store = DiskBlobStore::open(dir.string(), 300 * 1024);
        std::vector<std::vector<uint8_t>> bodies;
        // Incompressible bodies, so on-disk size ≈ raw size (+24 B header).
        for (uint8_t i = 0; i < 3; ++i) bodies.push_back(noise(100 * 1024 - 24, 10u + i));
        for (const auto& body : bodies) {
            store->store(hashBytes(body.data(), body.size()), body);
            store->flush();
        }
        CHECK(store->count() == 3);
        auto fourth = noise(100 * 1024 - 24, 20);
        store->store(hashBytes(fourth.data(), fourth.size()), fourth);
        store->flush();
        CHECK(store->count() == 3);
        std::vector<uint8_t> out;
        CHECK(!store->load(hashBytes(bodies[0].data(), bodies[0].size()), out));  // oldest gone
        CHECK(store->load(hashBytes(fourth.data(), fourth.size()), out) && out == fourth);

        auto pinned = store->inventory();  // pins all three
        CHECK(pinned.size() == 3);
        auto fifth = noise(100 * 1024 - 24, 30);
        store->store(hashBytes(fifth.data(), fifth.size()), fifth);
        store->flush();
        for (const auto& h : pinned) CHECK(store->load(h, out));
        // The newcomer is the only unpinned entry, so it is the one evicted.
        CHECK(!store->load(hashBytes(fifth.data(), fifth.size()), out));
        CHECK(store->totalBytes() <= 300 * 1024);
    }

    fs::remove_all(dir);
    std::printf("check-blobstore OK\n");
    return 0;
}
