// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Desktop / web: no attitude sensor (🎯T219.1).

#include "Attitude.h"

namespace spyder {

std::unique_ptr<AttitudeSource> makeAttitudeSource(int /*hz*/) {
    return nullptr;
}

} // namespace spyder
