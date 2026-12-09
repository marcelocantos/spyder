// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Compiles the C++ pigeon framer (player/src/PigeonFraming.cpp, the code
// PigeonLink.cpp sends and receives with) against the fragment vector the
// Go framing test reads. Run via `make -C player check-pigeon-framing`,
// which the repo-root `make check-wire` invokes.

#include <player/PigeonFraming.h>

#include <climits>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <string>
#include <vector>

namespace {

struct Case {
    std::string name;
    // A recv case is fed to the receiver only. The sender is not asked to
    // produce its fragments, so it has no max line.
    bool recvOnly = false;
    int maxPayload = -1;
    bool sawMsg = false;
    std::vector<uint8_t> msg;
    std::vector<std::vector<uint8_t>> frags;
};

struct Vector {
    bool sawFlag = false;
    bool sawMaxFragment = false;
    bool sawMaxMessage = false;
    unsigned flagFinal = 0;
    unsigned long long maxFragment = 0;
    unsigned long long maxMessage = 0;
    std::vector<Case> cases;
};

[[noreturn]] void fail(const std::string& msg) {
    std::fprintf(stderr, "check-pigeon-framing FAIL: %s\n", msg.c_str());
    std::exit(1);
}

std::vector<uint8_t> parseHex(const std::string& hex, const std::string& where) {
    if (hex.size() % 2 != 0) fail(where + ": odd-length hex");
    std::vector<uint8_t> out;
    out.reserve(hex.size() / 2);
    auto nybble = [&](char c) -> int {
        if (c >= '0' && c <= '9') return c - '0';
        if (c >= 'a' && c <= 'f') return c - 'a' + 10;
        if (c >= 'A' && c <= 'F') return c - 'A' + 10;
        fail(where + ": bad hex digit");
    };
    for (size_t i = 0; i < hex.size(); i += 2) {
        out.push_back(static_cast<uint8_t>((nybble(hex[i]) << 4) | nybble(hex[i + 1])));
    }
    return out;
}

std::string hexOf(const std::vector<uint8_t>& b) {
    static const char* kDigits = "0123456789abcdef";
    std::string s;
    s.resize(b.size() * 2);
    for (size_t i = 0; i < b.size(); ++i) {
        s[i * 2] = kDigits[b[i] >> 4];
        s[i * 2 + 1] = kDigits[b[i] & 0xf];
    }
    return s;
}

unsigned long long parseU(const std::string& s, const std::string& where) {
    if (s.empty()) fail(where + ": missing number");
    char* end = nullptr;
    unsigned long long v = std::strtoull(s.c_str(), &end, 10);
    if (end != s.c_str() + s.size()) fail(where + ": bad number " + s);
    return v;
}

void finishCase(Case& cur, Vector& v) {
    if (cur.name.empty()) return;
    if (!cur.sawMsg || cur.frags.empty() || (cur.maxPayload < 0) != cur.recvOnly) {
        fail("case " + cur.name + " is incomplete");
    }
    for (const auto& c : v.cases) {
        if (c.name == cur.name) fail("duplicate case " + cur.name);
    }
    v.cases.push_back(std::move(cur));
    cur = Case{};
}

Vector loadVector(const std::string& path) {
    std::ifstream in(path);
    if (!in) fail("cannot open " + path);
    Vector v;
    Case cur;
    std::string line;
    int lineNo = 0;
    while (std::getline(in, line)) {
        ++lineNo;
        if (line.size() > (1u << 20)) fail("line " + std::to_string(lineNo) + " is too long");
        if (!line.empty() && line.back() == '\r') line.pop_back();
        const auto start = line.find_first_not_of(" \t");
        if (start == std::string::npos) {
            finishCase(cur, v);
            continue;
        }
        line = line.substr(start);
        const auto end = line.find_last_not_of(" \t");
        line = line.substr(0, end + 1);
        if (line[0] == '#') continue;
        const auto sp = line.find(' ');
        const std::string key = line.substr(0, sp);
        const std::string rest = sp == std::string::npos ? "" : line.substr(sp + 1);
        const std::string where = "line " + std::to_string(lineNo);
        if (key == "const") {
            if (!cur.name.empty()) fail(where + ": const inside a case");
            const auto sp2 = rest.find(' ');
            if (sp2 == std::string::npos) fail(where + ": const needs a name and a value");
            const std::string name = rest.substr(0, sp2);
            const auto val = parseU(rest.substr(sp2 + 1), where);
            if (name == "flag_final") {
                if (v.sawFlag) fail("duplicate flag_final");
                if (val > 255) fail("flag_final does not fit a byte");
                v.flagFinal = static_cast<unsigned>(val);
                v.sawFlag = true;
            } else if (name == "max_fragment_payload") {
                if (v.sawMaxFragment) fail("duplicate max_fragment_payload");
                v.maxFragment = val;
                v.sawMaxFragment = true;
            } else if (name == "max_wire_message") {
                if (v.sawMaxMessage) fail("duplicate max_wire_message");
                v.maxMessage = val;
                v.sawMaxMessage = true;
            } else {
                fail(where + ": unknown const " + name);
            }
        } else if (key == "case" || key == "recv") {
            finishCase(cur, v);
            if (rest.empty() || rest.find(' ') != std::string::npos) fail(where + ": " + key + " needs one name");
            cur.name = rest;
            cur.recvOnly = key == "recv";
        } else if (key == "max") {
            if (cur.name.empty()) fail(where + ": max outside a case");
            if (cur.recvOnly) fail(where + ": max in a recv case");
            if (cur.maxPayload >= 0) fail(where + ": duplicate max");
            const auto val = parseU(rest, where);
            if (val > static_cast<unsigned long long>(INT32_MAX)) fail(where + ": max does not fit");
            cur.maxPayload = static_cast<int>(val);
        } else if (key == "msg") {
            if (cur.name.empty()) fail(where + ": msg outside a case");
            if (cur.sawMsg) fail(where + ": duplicate msg");
            cur.msg = parseHex(rest, where);
            cur.sawMsg = true;
        } else if (key == "frag") {
            if (cur.name.empty()) fail(where + ": frag outside a case");
            auto frag = parseHex(rest, where);
            if (frag.empty()) fail(where + ": fragment needs a flags byte");
            cur.frags.push_back(std::move(frag));
        } else {
            fail(where + ": unknown line");
        }
    }
    if (in.bad()) fail("read error on " + path);
    finishCase(cur, v);
    if (!v.sawFlag || !v.sawMaxFragment || !v.sawMaxMessage) fail("vector is missing a const");
    if (v.cases.empty()) fail("vector has no cases");
    return v;
}

// The receiver's refusals. No vector line can carry a 16 MiB message, so
// these are built from the constants the vector has already pinned. The Go
// side has the same checks in TestRecvFragmentedRefusals.
void checkRefusals() {
    using spyder::FramePush;
    using spyder::kMaxFragmentPayload;
    using spyder::kMaxMessage;

    const uint8_t marker[] = {0x00, 0x5a};
    std::vector<uint8_t> acc;
    if (spyder::pushFragment(acc, marker, sizeof marker) != FramePush::NeedMore) {
        fail("refusals: a non-final fragment did not ask for more");
    }
    if (spyder::pushFragment(acc, marker, 0) != FramePush::Empty) {
        fail("refusals: a fragment with no flags byte was not refused");
    }
    if (acc != std::vector<uint8_t>{0x5a}) fail("refusals: a refused empty fragment changed the message");

    // Fill to just under the cap with the largest non-final fragments.
    std::vector<uint8_t> full(1 + kMaxFragmentPayload, 0x00);
    acc.clear();
    while (kMaxMessage - acc.size() >= kMaxFragmentPayload) {
        if (spyder::pushFragment(acc, full.data(), full.size()) != FramePush::NeedMore) {
            fail("refusals: a full non-final fragment under the cap was refused");
        }
    }
    const size_t room = kMaxMessage - acc.size();
    const size_t before = acc.size();

    std::vector<uint8_t> over(1 + room + 1, 0x00);
    over[0] = spyder::kFlagFinal;
    if (spyder::pushFragment(acc, over.data(), over.size()) != FramePush::TooLarge) {
        fail("refusals: a message one byte over kMaxMessage was not refused");
    }
    if (acc.size() != before) fail("refusals: a refused oversize fragment changed the message");

    std::vector<uint8_t> exact(1 + room, 0x00);
    exact[0] = spyder::kFlagFinal;
    if (spyder::pushFragment(acc, exact.data(), exact.size()) != FramePush::Done) {
        fail("refusals: a message of exactly kMaxMessage was refused");
    }
    if (acc.size() != kMaxMessage) fail("refusals: the largest message did not reassemble whole");
}

} // namespace

int main(int argc, char** argv) {
    if (argc != 2) {
        std::fprintf(stderr, "usage: check-pigeon-framing <pigeon-framing.txt>\n");
        return 2;
    }
    const Vector v = loadVector(argv[1]);
    if (spyder::kFlagFinal != v.flagFinal) {
        fail("kFlagFinal is " + std::to_string(spyder::kFlagFinal) +
             ", vector has " + std::to_string(v.flagFinal));
    }
    if (spyder::kMaxFragmentPayload != v.maxFragment) {
        fail("kMaxFragmentPayload is " + std::to_string(spyder::kMaxFragmentPayload) +
             ", vector has " + std::to_string(v.maxFragment));
    }
    if (spyder::kMaxMessage != v.maxMessage) {
        fail("kMaxMessage is " + std::to_string(spyder::kMaxMessage) +
             ", vector has " + std::to_string(v.maxMessage));
    }

    for (const auto& c : v.cases) {
        if (!c.recvOnly) {
            std::vector<uint8_t> frag;
            size_t off = 0;
            size_t i = 0;
            do {
                off += spyder::writeFragment(c.msg.data(), c.msg.size(), off, c.maxPayload, frag);
                if (i >= c.frags.size()) {
                    fail("case " + c.name + ": framer wrote an extra fragment " + hexOf(frag));
                }
                if (frag != c.frags[i]) {
                    fail("case " + c.name + " fragment " + std::to_string(i) +
                         ": framer " + hexOf(frag) + ", vector " + hexOf(c.frags[i]));
                }
                ++i;
            } while (off < c.msg.size());
            if (i != c.frags.size()) {
                fail("case " + c.name + ": framer wrote " + std::to_string(i) +
                     " fragments, vector has " + std::to_string(c.frags.size()));
            }
        }

        std::vector<uint8_t> acc;
        for (size_t j = 0; j < c.frags.size(); ++j) {
            const auto st = spyder::pushFragment(acc, c.frags[j].data(), c.frags[j].size());
            const bool last = j + 1 == c.frags.size();
            if (last) {
                if (st != spyder::FramePush::Done) {
                    fail("case " + c.name + ": last fragment did not end the message");
                }
            } else if (st != spyder::FramePush::NeedMore) {
                fail("case " + c.name + ": fragment " + std::to_string(j) +
                     " ended the message early");
            }
        }
        if (acc != c.msg) {
            fail("case " + c.name + ": reassembled " + hexOf(acc) + ", vector message " + hexOf(c.msg));
        }
    }

    checkRefusals();

    std::printf("check-pigeon-framing OK (%zu cases)\n", v.cases.size());
    return 0;
}
