// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Small secrets the player keeps across launches (🎯T93.3): its pigeon
// identity and its binding to a spyder daemon. One implementation per
// platform: the Keychain on iOS (SecretStore_ios.mm), Android Keystore-backed
// storage on Android (SecretStore_android.cpp), and 0600 files under the
// app data directory on desktop (SecretStore_file.cpp).
#pragma once

#include <cstdint>
#include <string>
#include <vector>

namespace spyder::secret {

// Keys are short ASCII names ("pigeon.identity", "pigeon.binding").
bool load(const std::string& key, std::vector<uint8_t>& out);
bool save(const std::string& key, const std::vector<uint8_t>& value);
void erase(const std::string& key);

// Desktop only: keep the files in dir instead of the app data directory
// (tests run several players side by side). Ignored on mobile.
void setDirectory(const std::string& dir);

// Where the secrets live, for logs ("Keychain", a directory, ...).
std::string describe();

} // namespace spyder::secret
