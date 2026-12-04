// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T219.4 Android simulated purchase sheet: an AlertDialog built by
// com.spyder.player.IapSheet, shown through PlayerActivity.showIapSheet /
// dismissIapSheet (instance methods: an SDL thread's FindClass cannot see
// app classes, the activity's own class can). The dialog answers on the UI
// thread through IapSheet.nativeResult below.

#include "IapSheet.h"

#include <SDL3/SDL_system.h>
#include <jni.h>
#include <spdlog/spdlog.h>

#include <cstdlib>
#include <map>
#include <mutex>
#include <string>

namespace spyder::iapsheet {

namespace {

std::mutex g_mu;
std::map<std::uint32_t, Done> g_open;

// Call activity.<name>(sig) with the given args. False when the activity or
// method is missing (an activity without the hooks: no sheet, no bit).
template <typename... Args>
bool callActivity(const char* name, const char* sig, Args... args) {
    auto* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
    if (!env) return false;
    auto activity = static_cast<jobject>(SDL_GetAndroidActivity());
    if (!activity) return false;
    jclass cls = env->GetObjectClass(activity);
    jmethodID m = env->GetMethodID(cls, name, sig);
    bool ok = m != nullptr;
    if (!m) {
        env->ExceptionClear();
    } else {
        env->CallVoidMethod(activity, m, args...);
        if (env->ExceptionCheck()) {
            env->ExceptionDescribe();
            env->ExceptionClear();
            ok = false;
        }
    }
    env->DeleteLocalRef(cls);
    env->DeleteLocalRef(activity);
    return ok;
}

bool hasMethod(const char* name, const char* sig) {
    auto* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
    if (!env) return false;
    auto activity = static_cast<jobject>(SDL_GetAndroidActivity());
    if (!activity) return false;
    jclass cls = env->GetObjectClass(activity);
    const bool ok = env->GetMethodID(cls, name, sig) != nullptr;
    if (!ok) env->ExceptionClear();
    env->DeleteLocalRef(cls);
    env->DeleteLocalRef(activity);
    return ok;
}

constexpr const char* kShowSig =
    "(ILjava/lang/String;Ljava/lang/String;Ljava/lang/String;)V";

} // namespace

bool available() {
    const char* off = std::getenv("SPYDER_PLAYER_NO_IAP");
    if (off && *off && std::string(off) != "0") return false;
    return hasMethod("showIapSheet", kShowSig);
}

void show(const Listing& l, Done done) {
    {
        std::lock_guard lk(g_mu);
        g_open[l.requestId] = done;
    }
    auto* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
    bool shown = false;
    if (env) {
        const std::string title = sheetTitle();
        const std::string message = sheetMessage(l);
        const std::string buy = "Buy " + l.price;
        jstring jt = env->NewStringUTF(title.c_str());
        jstring jm = env->NewStringUTF(message.c_str());
        jstring jb = env->NewStringUTF(buy.c_str());
        shown = callActivity("showIapSheet", kShowSig, static_cast<jint>(l.requestId), jt, jm, jb);
        env->DeleteLocalRef(jt);
        env->DeleteLocalRef(jm);
        env->DeleteLocalRef(jb);
    }
    if (!shown) {
        SPDLOG_WARN("IapSheet: PlayerActivity.showIapSheet unavailable");
        Done d;
        {
            std::lock_guard lk(g_mu);
            auto it = g_open.find(l.requestId);
            if (it == g_open.end()) return;
            d = std::move(it->second);
            g_open.erase(it);
        }
        d(l.requestId, Choice::Failed, "the player could not show a purchase sheet");
    }
}

void dismiss(std::uint32_t requestId) {
    {
        std::lock_guard lk(g_mu);
        if (g_open.erase(requestId) == 0) return;
    }
    callActivity("dismissIapSheet", "(I)V", static_cast<jint>(requestId));
}

} // namespace spyder::iapsheet

// UI thread: the user chose Buy (bought=true) or Cancel / back (false).
extern "C" JNIEXPORT void JNICALL
Java_com_spyder_player_IapSheet_nativeResult(JNIEnv*, jclass, jint requestId, jboolean bought) {
    using namespace spyder::iapsheet;
    Done d;
    {
        std::lock_guard lk(g_mu);
        auto it = g_open.find(static_cast<std::uint32_t>(requestId));
        if (it == g_open.end()) return;  // dismissed first
        d = std::move(it->second);
        g_open.erase(it);
    }
    d(static_cast<std::uint32_t>(requestId), bought ? Choice::Buy : Choice::Cancel, {});
}
