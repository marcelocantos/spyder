// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// FFmpeg software H.264 decoder (Android). The Android VideoDecoder uses the
// hardware decoder (MediaCodec) first and falls back to this one when
// MediaCodec fails to start, reports an output format the player cannot
// upload, or stalls (🎯T255). Same surface as spyder::VideoDecoder.
#pragma once

#include <player/VideoDecoder.h>

#include <cstddef>
#include <cstdint>
#include <memory>

namespace spyder {

class FfmpegH264Decoder {
public:
    explicit FfmpegH264Decoder(VideoDecoder::FrameCallback onFrame);
    ~FfmpegH264Decoder();

    void setParameterSets(const uint8_t* sps, size_t spsSize,
                          const uint8_t* pps, size_t ppsSize);
    void decode(const uint8_t* nalData, size_t nalSize);
    void decodeAccessUnit(const uint8_t* avccData, size_t avccSize, bool keyframe);
    void flush();

private:
    struct M;
    std::unique_ptr<M> m;
};

} // namespace spyder
