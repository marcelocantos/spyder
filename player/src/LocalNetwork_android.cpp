// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Android: ask the activity (PlayerActivity.getLocalNetworkState, which
// delegates to LocalNetworkAccess.java). Callable from any thread: the class
// comes from the activity object, not FindClass, whose class loader on a
// worker thread cannot see app classes. If the call fails, report Granted so
// pigeon tries the LAN path and logs its own reason, as before this check.

#include <player/LocalNetwork.h>

#include <SDL3/SDL_system.h>
#include <jni.h>
#include <spdlog/spdlog.h>

namespace spyder::localnet {

Access access() {
    JNIEnv* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
    if (!env) return Access::Granted;
    jobject activity = static_cast<jobject>(SDL_GetAndroidActivity());
    if (!activity) return Access::Granted;
    jclass cls = env->GetObjectClass(activity);
    jmethodID m = env->GetMethodID(cls, "getLocalNetworkState", "()I");
    jint state = static_cast<jint>(Access::Granted);
    if (m) {
        state = env->CallIntMethod(activity, m);
    }
    if (env->ExceptionCheck()) {
        env->ExceptionClear();
        SPDLOG_WARN("localnet: getLocalNetworkState failed; assuming granted");
        state = static_cast<jint>(Access::Granted);
    }
    env->DeleteLocalRef(cls);
    env->DeleteLocalRef(activity);
    switch (state) {
    case static_cast<jint>(Access::Pending): return Access::Pending;
    case static_cast<jint>(Access::Denied): return Access::Denied;
    case static_cast<jint>(Access::NotGranted): return Access::NotGranted;
    default: return Access::Granted;
    }
}

} // namespace spyder::localnet
