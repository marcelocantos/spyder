// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Oracle for callWithDeadline (🎯T270): a call that returns in time hands its
// result to the caller; a call that outlives the deadline is abandoned at the
// deadline and hands its result to `late` exactly once when it returns.
// Run via `make -C player check-deadline-call`.

#include <player/DeadlineCall.h>

#include <atomic>
#include <chrono>
#include <cstdio>
#include <future>
#include <string>

using namespace std::chrono;
using spyder::callWithDeadline;

static int failures = 0;

static void check(bool ok, const char* what) {
    std::printf("%s %s\n", ok ? "ok  " : "FAIL", what);
    if (!ok) ++failures;
}

int main() {
    // 1. In time: the caller gets the result; late is never called.
    {
        std::atomic<int> lateCalls{0};
        auto r = callWithDeadline<std::string>([] { return std::string("fast"); },
                                               milliseconds(2000),
                                               [&](std::string) { ++lateCalls; });
        check(r && *r == "fast", "a call that returns in time gives its result to the caller");
        std::this_thread::sleep_for(milliseconds(50));
        check(lateCalls == 0, "late is not called for a call that returned in time");
    }

    // 2. Blocked past the deadline: abandoned at the deadline, then the
    //    result reaches late exactly once when the call returns.
    {
        std::promise<void> release;
        auto released = release.get_future().share();
        std::promise<std::string> lateGot;
        auto lateFut = lateGot.get_future();
        std::atomic<int> lateCalls{0};
        const auto t0 = steady_clock::now();
        auto r = callWithDeadline<std::string>(
            [released] {
                released.wait();
                return std::string("slow");
            },
            milliseconds(200),
            [&](std::string s) {
                if (++lateCalls == 1) lateGot.set_value(std::move(s));
            });
        const auto waited = duration_cast<milliseconds>(steady_clock::now() - t0).count();
        check(!r, "a call blocked past the deadline is abandoned");
        check(waited >= 190 && waited < 1500, "the caller waits about the deadline, no longer");
        check(lateFut.wait_for(milliseconds(100)) == std::future_status::timeout,
              "late waits for the abandoned call to return");
        release.set_value();
        check(lateFut.wait_for(milliseconds(2000)) == std::future_status::ready &&
                  lateFut.get() == "slow",
              "late receives the abandoned call's result");
        std::this_thread::sleep_for(milliseconds(50));
        check(lateCalls == 1, "late is called exactly once");
    }

    // 3. A result that is not copyable moves through (owned handles).
    {
        auto r = callWithDeadline<std::unique_ptr<int>>([] { return std::make_unique<int>(7); },
                                                        milliseconds(2000),
                                                        [](std::unique_ptr<int>) {});
        check(r && *r && **r == 7, "move-only results reach the caller");
    }

    std::printf("%s\n", failures ? "check-deadline-call: FAILED" : "check-deadline-call: all passed");
    return failures ? 1 : 0;
}
