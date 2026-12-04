// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Platforms without a queryable local-network gate (desktop, iOS, web).

#include <player/LocalNetwork.h>

namespace spyder::localnet {

Access access() { return Access::Granted; }

} // namespace spyder::localnet
