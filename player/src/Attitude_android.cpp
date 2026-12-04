// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Android attitude source (🎯T219.1): Sensor.TYPE_GAME_ROTATION_VECTOR, the
// sensor ge's GeActivity feeds to Context::parallax() in direct mode.
// PlayerActivity owns the SensorEventListener (it must live on the Java side
// and follow onPause / onResume); native starts it, polls the latest
// quaternion each frame, and stops it.
//
//   void    startAttitude(int hz)  — register the listener at ~hz
//   void    stopAttitude()
//   float[] getAttitude()          — {x, y, z, w}, or null before a reading

#include "Attitude.h"

#include <SDL3/SDL_system.h>
#include <jni.h>
#include <spdlog/spdlog.h>

namespace spyder {

namespace {

bool clearException(JNIEnv* env) {
    if (!env->ExceptionCheck()) return false;
    env->ExceptionDescribe();
    env->ExceptionClear();
    return true;
}

class AndroidAttitudeSource final : public AttitudeSource {
public:
    AndroidAttitudeSource(JNIEnv* env, jobject activity, jmethodID start,
                          jmethodID stop, jmethodID get, int hz)
        : activity_(env->NewGlobalRef(activity)), stop_(stop), get_(get) {
        env->CallVoidMethod(activity_, start, jint(hz));
        clearException(env);
    }
    ~AndroidAttitudeSource() override {
        JNIEnv* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
        if (!env) return;
        env->CallVoidMethod(activity_, stop_);
        clearException(env);
        env->DeleteGlobalRef(activity_);
    }

    bool read(float q[4]) override {
        JNIEnv* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
        if (!env) return false;
        auto arr = static_cast<jfloatArray>(env->CallObjectMethod(activity_, get_));
        if (clearException(env) || !arr) return false;
        bool ok = false;
        if (env->GetArrayLength(arr) == 4) {
            env->GetFloatArrayRegion(arr, 0, 4, q);
            ok = true;
        }
        env->DeleteLocalRef(arr);
        return ok;
    }

private:
    jobject activity_;
    jmethodID stop_;
    jmethodID get_;
};

} // namespace

std::unique_ptr<AttitudeSource> makeAttitudeSource(int hz) {
    JNIEnv* env = static_cast<JNIEnv*>(SDL_GetAndroidJNIEnv());
    if (!env) return nullptr;
    auto activity = static_cast<jobject>(SDL_GetAndroidActivity());
    if (!activity) return nullptr;
    jclass cls = env->GetObjectClass(activity);
    jmethodID start = env->GetMethodID(cls, "startAttitude", "(I)V");
    jmethodID stop = start ? env->GetMethodID(cls, "stopAttitude", "()V") : nullptr;
    jmethodID get = stop ? env->GetMethodID(cls, "getAttitude", "()[F") : nullptr;
    clearException(env);
    env->DeleteLocalRef(cls);
    std::unique_ptr<AttitudeSource> src;
    if (start && stop && get) {
        src = std::make_unique<AndroidAttitudeSource>(env, activity, start, stop, get, hz);
    } else {
        SPDLOG_WARN("Attitude: activity has no startAttitude/stopAttitude/getAttitude");
    }
    env->DeleteLocalRef(activity);
    return src;
}

} // namespace spyder
