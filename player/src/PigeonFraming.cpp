// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include <player/PigeonFraming.h>

#include <algorithm>
#include <cstring>

namespace spyder {

namespace {

size_t payloadLimit(int maxPayload) {
    if (maxPayload <= 0) return kMaxFragmentPayload;
    const auto m = static_cast<size_t>(maxPayload);
    if (m > kMaxFragmentPayload) return kMaxFragmentPayload;
    return m;
}

} // namespace

size_t writeFragment(const uint8_t* data, size_t len, size_t off, int maxPayload,
                     std::vector<uint8_t>& frag) {
    const size_t n = std::min(len - off, payloadLimit(maxPayload));
    frag.resize(1 + n);
    frag[0] = (off + n == len) ? kFlagFinal : 0;
    if (n != 0) std::memcpy(frag.data() + 1, data + off, n);
    return n;
}

FramePush pushFragment(std::vector<uint8_t>& acc, const uint8_t* frag, size_t n) {
    if (n == 0) return FramePush::Empty;
    if (acc.size() + n - 1 > kMaxMessage) return FramePush::TooLarge;
    acc.insert(acc.end(), frag + 1, frag + n);
    if ((frag[0] & kFlagFinal) != 0) return FramePush::Done;
    return FramePush::NeedMore;
}

} // namespace spyder
