// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Durable, content-addressed blob cache for the player (🎯T128.5 / ge 🎯T204.9).
//
// Bodies of persist-flagged SP2S blobs (resource-creation assets) are kept on
// disk by content hash, so a glass that has seen an asset never downloads it
// again: at connect the player advertises what it holds (SP2H) and the server
// answers with BlobRefs, which the in-memory cmdstream::Cache resolves here.
//
// Layout: <dir>/<hh>/<32 hex>.blob — a 24-byte header ("SPB2", encoding, raw
// size, 64-bit checksum of the raw body) then the body, LZ4-compressed when
// that is smaller. The directory is
// the index — open() scans it, so there is no index file to corrupt. LRU order
// is the file mtime, refreshed on use. Size is bounded by a byte budget;
// eviction never removes a hash advertised to the server this session (pinned),
// so the budget is a soft cap if a session adds more than it can evict.
// Bodies are verified against the stored checksum on load; a bad file is
// deleted and reported as a miss (the player then asks the server to resend).
#pragma once

#include <player/CmdStream.h>

#include <cstdint>
#include <memory>
#include <string>
#include <vector>

namespace spyder {

class DiskBlobStore final : public cmdstream::BlobStore {
public:
    // Bodies smaller than this are not worth a file (shaders, small buffers
    // still come along: they are usually above it, and cheap to resend).
    static constexpr size_t kMinBodyBytes = 4096;

    // Open (creating) a store rooted at `dir` with an LRU byte budget.
    // Returns nullptr if the directory cannot be created.
    static std::unique_ptr<DiskBlobStore> open(const std::string& dir,
                                               uint64_t budgetBytes);

    // The platform default: <SDL pref path squz/spyder-player>/blobs with
    // 4 GB on desktop, 512 MB on iOS / Android (bytes on disk, compressed).
    // SPYDER_BLOB_CACHE_DIR and SPYDER_BLOB_CACHE_MB override; SPYDER_BLOB_CACHE_MB=0 disables. Returns
    // nullptr when disabled or unavailable (browser glass).
    static std::unique_ptr<DiskBlobStore> openDefault();

    ~DiskBlobStore() override;  // drains pending writes

    bool load(const cmdstream::Hash& h, std::vector<uint8_t>& out) override;
    void store(const cmdstream::Hash& h, const std::vector<uint8_t>& bytes) override;
    void touch(const cmdstream::Hash& h) override;

    // Every hash held, most recently used first, and pin them against
    // eviction for the rest of this process (they were promised to a server).
    std::vector<cmdstream::Hash> inventory();

    // Block until queued writes are on disk (tests, shutdown).
    void flush();

    uint64_t totalBytes() const;
    size_t count() const;
    const std::string& dir() const;

private:
    DiskBlobStore();
    struct M;
    std::unique_ptr<M> m;
};

} // namespace spyder
