// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// iOS secret store: the Keychain (service com.spyder.player, see
// ios/KeychainStore.mm). Each player variant has its own bundle ID and so its
// own Keychain items and its own binding.

#include <player/SecretStore.h>

#include "KeychainStore.h"

namespace spyder::secret {

bool load(const std::string& key, std::vector<uint8_t>& out) {
    const std::string v = keychainLoad(key);
    out.assign(v.begin(), v.end());
    return !out.empty();
}

bool save(const std::string& key, const std::vector<uint8_t>& value) {
    keychainSave(key, std::string(value.begin(), value.end()));
    return keychainLoad(key).size() == value.size();
}

void erase(const std::string& key) { keychainDelete(key); }

void setDirectory(const std::string&) {}

std::string describe() { return "the iOS Keychain"; }

} // namespace spyder::secret
