// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Android secret store: PlayerActivity.secret{Load,Save,Erase} encrypt each
// value with an AES-GCM key held in the Android Keystore and keep the
// ciphertext in private SharedPreferences.
//
// The class reference is cached on first use. That first use is on the SDL
// main thread (PigeonLink's constructor loads the identity), whose class
// loader can see app classes; worker threads that save later reuse it.

#include <player/SecretStore.h>

#include <SDL3/SDL_system.h>
#include <jni.h>
#include <spdlog/spdlog.h>

#include <mutex>

namespace spyder::secret {

namespace {

struct Jni {
    jclass cls = nullptr;
    jmethodID load = nullptr, save = nullptr, erase = nullptr;
};

Jni* jni(JNIEnv* env) {
    static std::once_flag once;
    static Jni j;
    std::call_once(once, [&] {
        jclass local = env->FindClass("com/spyder/player/PlayerActivity");
        if (!local) { env->ExceptionClear(); return; }
        j.cls = static_cast<jclass>(env->NewGlobalRef(local));
        env->DeleteLocalRef(local);
        j.load = env->GetStaticMethodID(j.cls, "secretLoad", "(Ljava/lang/String;)[B");
        j.save = env->GetStaticMethodID(j.cls, "secretSave", "(Ljava/lang/String;[B)Z");
        j.erase = env->GetStaticMethodID(j.cls, "secretErase", "(Ljava/lang/String;)V");
        if (env->ExceptionCheck()) env->ExceptionClear();
    });
    return (j.cls && j.load && j.save && j.erase) ? &j : nullptr;
}

JNIEnv* env() { return static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv()); }

} // namespace

bool load(const std::string& key, std::vector<uint8_t>& out) {
    JNIEnv* e = env();
    Jni* j = e ? jni(e) : nullptr;
    if (!j) return false;
    jstring k = e->NewStringUTF(key.c_str());
    auto arr = static_cast<jbyteArray>(e->CallStaticObjectMethod(j->cls, j->load, k));
    e->DeleteLocalRef(k);
    if (e->ExceptionCheck()) { e->ExceptionClear(); return false; }
    if (!arr) return false;
    const jsize n = e->GetArrayLength(arr);
    out.resize(static_cast<size_t>(n));
    e->GetByteArrayRegion(arr, 0, n, reinterpret_cast<jbyte*>(out.data()));
    e->DeleteLocalRef(arr);
    return n > 0;
}

bool save(const std::string& key, const std::vector<uint8_t>& value) {
    JNIEnv* e = env();
    Jni* j = e ? jni(e) : nullptr;
    if (!j) return false;
    jstring k = e->NewStringUTF(key.c_str());
    jbyteArray arr = e->NewByteArray(static_cast<jsize>(value.size()));
    e->SetByteArrayRegion(arr, 0, static_cast<jsize>(value.size()),
                          reinterpret_cast<const jbyte*>(value.data()));
    const jboolean ok = e->CallStaticBooleanMethod(j->cls, j->save, k, arr);
    e->DeleteLocalRef(k);
    e->DeleteLocalRef(arr);
    if (e->ExceptionCheck()) { e->ExceptionClear(); return false; }
    return ok == JNI_TRUE;
}

void erase(const std::string& key) {
    JNIEnv* e = env();
    Jni* j = e ? jni(e) : nullptr;
    if (!j) return;
    jstring k = e->NewStringUTF(key.c_str());
    e->CallStaticVoidMethod(j->cls, j->erase, k);
    e->DeleteLocalRef(k);
    if (e->ExceptionCheck()) e->ExceptionClear();
}

void setDirectory(const std::string&) {}

std::string describe() { return "Android Keystore-encrypted preferences"; }

} // namespace spyder::secret
