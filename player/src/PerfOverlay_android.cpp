// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T220 on-glass performance overlay (Android): hands the text to
// com.spyder.player.PerfOverlay.show, which owns a TextView over the SDL
// surface on the UI thread.

#include "PerfSession.h"

#include <SDL3/SDL_system.h>
#include <jni.h>

namespace spyder {

void perfOverlayShow(SDL_Window*, const std::string& text) {
    auto* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
    if (!env) return;
    jclass cls = env->FindClass("com/spyder/player/PerfOverlay");
    if (!cls) { env->ExceptionClear(); return; }
    jmethodID mid = env->GetStaticMethodID(cls, "show", "(Ljava/lang/String;)V");
    if (!mid) { env->ExceptionClear(); env->DeleteLocalRef(cls); return; }
    jstring s = env->NewStringUTF(text.c_str());
    env->CallStaticVoidMethod(cls, mid, s);
    if (env->ExceptionCheck()) env->ExceptionClear();
    env->DeleteLocalRef(s);
    env->DeleteLocalRef(cls);
}

} // namespace spyder
