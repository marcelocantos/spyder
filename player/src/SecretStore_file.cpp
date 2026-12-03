// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Desktop secret store: one 0600 file per key under
// <SDL pref path squz/spyder-player>/pigeon/ (or setDirectory's dir).

#include <player/SecretStore.h>

#include <SDL3/SDL_filesystem.h>
#include <spdlog/spdlog.h>

#include <fcntl.h>
#include <sys/stat.h>
#include <unistd.h>

#include <filesystem>
#include <fstream>
#include <iterator>
#include <mutex>

namespace spyder::secret {

namespace {

std::mutex g_mu;
std::string g_dir;

std::string dirLocked() {
    if (g_dir.empty()) {
        if (char* pref = SDL_GetPrefPath("squz", "spyder-player")) {
            g_dir = std::string(pref) + "pigeon";
            SDL_free(pref);
        } else {
            g_dir = "pigeon";
        }
    }
    return g_dir;
}

} // namespace

void setDirectory(const std::string& dir) {
    std::lock_guard<std::mutex> lk(g_mu);
    g_dir = dir;
}

std::string describe() {
    std::lock_guard<std::mutex> lk(g_mu);
    return dirLocked();
}

bool load(const std::string& key, std::vector<uint8_t>& out) {
    std::lock_guard<std::mutex> lk(g_mu);
    std::ifstream in(dirLocked() + "/" + key, std::ios::binary);
    if (!in) return false;
    out.assign(std::istreambuf_iterator<char>(in), std::istreambuf_iterator<char>());
    return !out.empty();
}

bool save(const std::string& key, const std::vector<uint8_t>& value) {
    std::lock_guard<std::mutex> lk(g_mu);
    const std::string dir = dirLocked();
    std::error_code ec;
    std::filesystem::create_directories(dir, ec);
    if (ec) {
        SPDLOG_ERROR("secret: cannot create {}: {}", dir, ec.message());
        return false;
    }
    ::chmod(dir.c_str(), 0700);
    // Write a temp file created 0600, then rename over the old one.
    const std::string path = dir + "/" + key;
    const std::string tmp = path + ".tmp";
    int fd = ::open(tmp.c_str(), O_WRONLY | O_CREAT | O_TRUNC, 0600);
    if (fd < 0) {
        SPDLOG_ERROR("secret: cannot write {}", tmp);
        return false;
    }
    size_t off = 0;
    while (off < value.size()) {
        ssize_t n = ::write(fd, value.data() + off, value.size() - off);
        if (n <= 0) {
            ::close(fd);
            ::unlink(tmp.c_str());
            return false;
        }
        off += static_cast<size_t>(n);
    }
    ::fsync(fd);
    ::close(fd);
    if (::rename(tmp.c_str(), path.c_str()) != 0) {
        ::unlink(tmp.c_str());
        return false;
    }
    return true;
}

void erase(const std::string& key) {
    std::lock_guard<std::mutex> lk(g_mu);
    ::unlink((dirLocked() + "/" + key).c_str());
}

} // namespace spyder::secret
