// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Glass effects on the Android player (🎯T219.2 / 🎯T219.5): JNI into
// com.spyder.player.GlassEffects, loaded through the activity's class
// loader (the SDL main thread's FindClass only sees system classes).

#include <player/GlassEffects.h>

#include <SDL3/SDL.h>
#include <jni.h>
#include <spdlog/spdlog.h>

namespace spyder::glassfx::platform {

namespace {

constexpr const char* kHelperClass = "com.spyder.player.GlassEffects";

struct Jni {
    JNIEnv* env = nullptr;
    jobject activity = nullptr;
    jclass helper = nullptr;

    Jni() {
        env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
        if (!env) return;
        activity = static_cast<jobject>(SDL_GetAndroidActivity());
        if (!activity) return;
        jclass actCls = env->GetObjectClass(activity);
        jmethodID getCl = env->GetMethodID(actCls, "getClassLoader",
                                           "()Ljava/lang/ClassLoader;");
        jobject loader = getCl ? env->CallObjectMethod(activity, getCl) : nullptr;
        if (loader) {
            jclass clCls = env->GetObjectClass(loader);
            jmethodID loadClass = env->GetMethodID(
                clCls, "loadClass", "(Ljava/lang/String;)Ljava/lang/Class;");
            jstring name = env->NewStringUTF(kHelperClass);
            helper = static_cast<jclass>(env->CallObjectMethod(loader, loadClass, name));
            env->DeleteLocalRef(name);
            env->DeleteLocalRef(clCls);
            env->DeleteLocalRef(loader);
        }
        env->DeleteLocalRef(actCls);
        clearException();
    }
    ~Jni() {
        if (!env) return;
        if (helper) env->DeleteLocalRef(helper);
        if (activity) env->DeleteLocalRef(activity);
    }
    bool ok() const { return env && activity && helper; }
    bool clearException() {
        if (!env || !env->ExceptionCheck()) return false;
        env->ExceptionDescribe();
        env->ExceptionClear();
        return true;
    }
};

} // namespace

std::string haptic(std::uint8_t style) {
    Jni j;
    if (!j.ok()) {
        SPDLOG_WARN("GlassEffects: {} unavailable", kHelperClass);
        return {};
    }
    jmethodID m = j.env->GetStaticMethodID(
        j.helper, "haptic", "(Landroid/app/Activity;I)Ljava/lang/String;");
    if (!m) { j.clearException(); return {}; }
    auto s = static_cast<jstring>(
        j.env->CallStaticObjectMethod(j.helper, m, j.activity, jint(style)));
    if (j.clearException() || !s) return {};
    const char* c = j.env->GetStringUTFChars(s, nullptr);
    std::string out = c ? c : "";
    if (c) j.env->ReleaseStringUTFChars(s, c);
    j.env->DeleteLocalRef(s);
    return out;
}

bool share(const std::string& text, const std::string& url) {
    Jni j;
    if (!j.ok()) return false;
    jmethodID m = j.env->GetStaticMethodID(
        j.helper, "share",
        "(Landroid/app/Activity;Ljava/lang/String;Ljava/lang/String;)Z");
    if (!m) { j.clearException(); return false; }
    jstring jt = j.env->NewStringUTF(text.c_str());
    jstring ju = j.env->NewStringUTF(url.c_str());
    const jboolean ok = j.env->CallStaticBooleanMethod(j.helper, m, j.activity, jt, ju);
    j.env->DeleteLocalRef(jt);
    j.env->DeleteLocalRef(ju);
    return !j.clearException() && ok == JNI_TRUE;
}

bool reviewPrompt() {
    Jni j;
    if (!j.ok()) return false;
    jmethodID m = j.env->GetStaticMethodID(j.helper, "reviewStandIn",
                                           "(Landroid/app/Activity;)Z");
    if (!m) { j.clearException(); return false; }
    const jboolean ok = j.env->CallStaticBooleanMethod(j.helper, m, j.activity);
    return !j.clearException() && ok == JNI_TRUE;
}

bool clipboardSet(const std::string& text) {
    return SDL_SetClipboardText(text.c_str());
}

} // namespace spyder::glassfx::platform
