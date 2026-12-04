// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Byte framing for a pigeon wire/ stream. PigeonLink.cpp sends and
// receives with these functions, and player/tools/check-pigeon-framing
// compiles this header against the shared vector. One flag bit or
// length here and another in the Go framer fails that check.

#pragma once

#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <cstring>
#include <vector>

namespace spyder {

constexpr uint8_t kPigeonFlagFinal = 0x01;
constexpr size_t kPigeonMaxMessage = 16u << 20;

// frameMessage splits data into fragments whose payload is at most
// maxPayload bytes. An empty message is one empty final fragment.
// Returns false when maxPayload is 0.
inline bool frameMessage(const uint8_t* data, size_t len, size_t maxPayload,
                         std::vector<std::vector<uint8_t>>& frags) {
    frags.clear();
    if (maxPayload == 0) return false;
    size_t off = 0;
    do {
        const size_t n = (len > off) ? std::min(len - off, maxPayload) : 0;
        std::vector<uint8_t> frag(1 + n);
        const bool final = (off + n == len);
        frag[0] = final ? kPigeonFlagFinal : 0;
        if (n != 0) std::memcpy(frag.data() + 1, data + off, n);
        frags.push_back(std::move(frag));
        off += n;
        if (final) break;
    } while (off < len);
    return true;
}

// acceptFragment appends one fragment's payload to out. done is set
// when the fragment's final bit is set. Empty fragments and a message
// past kPigeonMaxMessage are rejected. Bits other than bit 0 are ignored.
inline bool acceptFragment(const uint8_t* frag, size_t n, std::vector<uint8_t>& out, bool& done) {
    done = false;
    if (frag == nullptr || n == 0) return false;
    if (out.size() + n - 1 > kPigeonMaxMessage) return false;
    out.insert(out.end(), frag + 1, frag + static_cast<std::ptrdiff_t>(n));
    if ((frag[0] & kPigeonFlagFinal) != 0) done = true;
    return true;
}

} // namespace spyder
