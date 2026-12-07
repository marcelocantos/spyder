// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Fragment framing for a pigeon `wire/<server>` stream. One wire message
// is one or more pigeon messages:
//
//   byte 0    flags: bit 0 (kFlagFinal) set on the last fragment;
//             bits 1..7 are reserved (sent 0, ignored on receipt)
//   byte 1..  payload, possibly empty
//
// The same rules are internal/pigeonback/framing.go. Both sides read
// internal/pigeonback/testdata/pigeon-framing.txt, so a flag bit or a
// length that changes on only one side fails that check. This header does
// not include pigeon: the player tool must compile the framer without the
// ngtcp2 stack. PigeonLink.cpp static_asserts kMaxFragmentPayload against
// PIGEON_MAX_RECORD_PLAINTEXT.
#pragma once

#include <cstddef>
#include <cstdint>
#include <vector>

namespace spyder {

constexpr uint8_t kFlagFinal = 0x01;

// One pigeon record (PIGEON_MAX_MSG - 17) less the flags byte.
constexpr size_t kMaxFragmentPayload = (1u << 20) - 17 - 1;

// Largest reassembled wire message. Matches the daemon's loopback
// WebSocket read limit.
constexpr size_t kMaxMessage = 16u << 20;

// Writes the fragment of the message that starts at off into frag.
// Returns how many payload bytes it consumed. maxPayload <= 0, or
// greater than kMaxFragmentPayload, means kMaxFragmentPayload. An empty
// message is one empty final fragment.
size_t writeFragment(const uint8_t* data, size_t len, size_t off, int maxPayload,
                     std::vector<uint8_t>& frag);

enum class FramePush {
    NeedMore, // payload kept; the final flag was clear
    Done,     // payload kept; this fragment ended the message
    Empty,    // no flags byte
    TooLarge, // reassembled message would pass kMaxMessage
};

// Feeds one fragment into acc (the payload so far). On Empty or TooLarge,
// acc is left unchanged.
FramePush pushFragment(std::vector<uint8_t>& acc, const uint8_t* frag, size_t n);

} // namespace spyder
