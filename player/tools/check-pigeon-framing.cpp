// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Compiles player/include/player/PigeonFraming.h, the framer
// PigeonLink.cpp sends and receives with, against the shared vector.

#include <player/PigeonFraming.h>

#include <cctype>
#include <fstream>
#include <iostream>
#include <sstream>
#include <string>
#include <vector>

namespace {

int fail(const std::string& msg) {
    std::cerr << "check-pigeon-framing FAIL: " << msg << "\n";
    return 1;
}

int hexVal(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

bool decodeHex(const std::string& s, std::vector<uint8_t>& out) {
    if (s.size() % 2 != 0) return false;
    out.clear();
    for (size_t i = 0; i < s.size(); i += 2) {
        int hi = hexVal(s[i]), lo = hexVal(s[i + 1]);
        if (hi < 0 || lo < 0) return false;
        out.push_back(static_cast<uint8_t>((hi << 4) | lo));
    }
    return true;
}

std::vector<std::string> splitComma(const std::string& s) {
    std::vector<std::string> parts;
    std::string cur;
    for (char c : s) {
        if (c == ',') {
            parts.push_back(cur);
            cur.clear();
        } else {
            cur.push_back(c);
        }
    }
    parts.push_back(cur);
    return parts;
}

} // namespace

int main(int argc, char** argv) {
    if (argc != 2) return fail("usage: check-pigeon-framing VECTOR");
    std::ifstream in(argv[1]);
    if (!in) return fail(std::string("open ") + argv[1]);

    std::string flagHex, maxMessage;
    std::string line;
    int cases = 0;
    while (std::getline(in, line)) {
        if (line.empty() || line[0] == '#') continue;
        if (line.rfind("flag=", 0) == 0) {
            flagHex = line.substr(5);
            if (flagHex != "01" || spyder::kPigeonFlagFinal != 0x01) {
                return fail("flag bit is not 0x01");
            }
            continue;
        }
        if (line.rfind("max_message=", 0) == 0) {
            maxMessage = line.substr(12);
            if (maxMessage != "16777216" || spyder::kPigeonMaxMessage != (16u << 20)) {
                return fail("max message is not 16 MiB");
            }
            continue;
        }
        std::istringstream ls(line);
        std::string payloadS, msgHex, fragField;
        if (!(ls >> payloadS >> msgHex >> fragField)) return fail("bad line: " + line);
        if (msgHex == "-") msgHex.clear();
        size_t maxPayload = 0;
        try {
            maxPayload = static_cast<size_t>(std::stoul(payloadS));
        } catch (...) {
            return fail("bad payload: " + line);
        }
        std::vector<uint8_t> msg;
        if (!msgHex.empty() && !decodeHex(msgHex, msg)) return fail("bad msg hex: " + line);
        // Empty-message line "8  01" parses as payload + one field.
        if (fragField.find_first_not_of("0123456789abcdefABCDEF,") != std::string::npos) {
            return fail("bad frags: " + line);
        }
        std::vector<std::vector<uint8_t>> want;
        for (const auto& part : splitComma(fragField)) {
            std::vector<uint8_t> frag;
            if (!decodeHex(part, frag)) return fail("bad frag hex: " + line);
            want.push_back(std::move(frag));
        }
        std::vector<std::vector<uint8_t>> got;
        if (!spyder::frameMessage(msg.data(), msg.size(), maxPayload, got)) {
            return fail("frameMessage rejected: " + line);
        }
        if (got.size() != want.size()) return fail("fragment count: " + line);
        for (size_t i = 0; i < got.size(); i++) {
            if (got[i] != want[i]) return fail("fragment bytes: " + line);
        }
        std::vector<uint8_t> back;
        for (size_t i = 0; i < got.size(); i++) {
            bool done = false;
            if (!spyder::acceptFragment(got[i].data(), got[i].size(), back, done)) {
                return fail("acceptFragment: " + line);
            }
            if (done != (i + 1 == got.size())) return fail("final bit: " + line);
        }
        if (back != msg) return fail("round trip: " + line);
        cases++;
    }
    if (flagHex.empty() || maxMessage.empty() || cases < 1) return fail("vector has no cases");
    std::cout << "check-pigeon-framing: " << cases << " cases\n";
    return 0;
}
