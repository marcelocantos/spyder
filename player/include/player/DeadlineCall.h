// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// callWithDeadline — run a blocking call that may never return, and stop
// waiting for it after a deadline.
//
// The call runs on its own detached thread. If it returns within `wait`, its
// result is returned. Otherwise the call is abandoned: the caller gets
// nullopt at once, the thread runs on, and when the call finally returns its
// result goes to `late` on that thread (so the caller can release what it
// holds). Exactly one of the two receives the result.
//
// 🎯T270: on iOS, pigeon_connect's LAN dial blocks while the Local Network
// prompt is unanswered, and nothing can answer it in an unattended run.
#pragma once

#include <chrono>
#include <condition_variable>
#include <functional>
#include <memory>
#include <mutex>
#include <optional>
#include <thread>
#include <utility>

namespace spyder {

template <class R>
std::optional<R> callWithDeadline(std::function<R()> fn, std::chrono::milliseconds wait,
                                  std::function<void(R)> late) {
    struct State {
        std::mutex mu;
        std::condition_variable cv;
        std::optional<R> result;
        bool abandoned = false;
        std::function<void(R)> late;
    };
    auto st = std::make_shared<State>();
    st->late = std::move(late);
    std::thread([st, fn = std::move(fn)] {
        R r = fn();
        std::unique_lock<std::mutex> lk(st->mu);
        if (st->abandoned) {
            lk.unlock();
            if (st->late) st->late(std::move(r));
            return;
        }
        st->result.emplace(std::move(r));
        lk.unlock();
        st->cv.notify_all();
    }).detach();

    std::unique_lock<std::mutex> lk(st->mu);
    if (st->cv.wait_for(lk, wait, [&] { return st->result.has_value(); })) {
        return std::move(st->result);
    }
    st->abandoned = true;
    return std::nullopt;
}

} // namespace spyder
