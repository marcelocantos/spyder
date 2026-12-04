// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// 🎯T220 GPU frame time on GLES3, included at the end of
// SokolBackendGLES_android.c (the .so that issues sokol's GL calls on the
// current context). Uses GL_EXT_disjoint_timer_query TIME_ELAPSED around the
// frame (first pass → before sg_commit) when the driver advertises it;
// otherwise the timer stays off and GPU time is reported n/a. Results are
// read a few frames later without stalling; a disjoint event discards them.

#include <EGL/egl.h>
#include <string.h>

#ifndef GL_TIME_ELAPSED_EXT
#define GL_TIME_ELAPSED_EXT 0x88BF
#endif
#ifndef GL_GPU_DISJOINT_EXT
#define GL_GPU_DISJOINT_EXT 0x8FBB
#endif

#define SPYDER_GLT_SLOTS 8

typedef void (*spyder_PFNGLGETQUERYOBJECTUI64VEXT)(GLuint id, GLenum pname, GLuint64* params);

static struct {
    bool tried, ok;
    GLuint q[SPYDER_GLT_SLOTS];
    int state[SPYDER_GLT_SLOTS];  // 0 free, 1 active, 2 ended
    uint32_t next;
    int cur;
    spyder_PFNGLGETQUERYOBJECTUI64VEXT getU64;
} s_glt = {.cur = -1};

static bool spyder_glt_init(void) {
    if (s_glt.tried) return s_glt.ok;
    s_glt.tried = true;
    const char* ext = (const char*)glGetString(GL_EXTENSIONS);
    if (!ext || !strstr(ext, "GL_EXT_disjoint_timer_query")) return false;
    s_glt.getU64 = (spyder_PFNGLGETQUERYOBJECTUI64VEXT)eglGetProcAddress("glGetQueryObjectui64vEXT");
    if (!s_glt.getU64) return false;
    glGenQueries(SPYDER_GLT_SLOTS, s_glt.q);
    glGetError();
    s_glt.ok = true;
    return true;
}

__attribute__((visibility("default")))
void spyder_gles_gpu_timer_begin(void) {
    if (s_glt.cur >= 0 || !spyder_glt_init()) return;
    const int slot = (int)(s_glt.next % SPYDER_GLT_SLOTS);
    if (s_glt.state[slot] != 0) return;
    glBeginQuery(GL_TIME_ELAPSED_EXT, s_glt.q[slot]);
    s_glt.state[slot] = 1;
    s_glt.cur = slot;
}

__attribute__((visibility("default")))
void spyder_gles_gpu_timer_end(void) {
    if (s_glt.cur < 0) return;
    glEndQuery(GL_TIME_ELAPSED_EXT);
    s_glt.state[s_glt.cur] = 2;
    s_glt.cur = -1;
    s_glt.next++;
}

__attribute__((visibility("default")))
void spyder_gles_gpu_timer_abandon(void) {
    if (s_glt.cur >= 0) {
        glEndQuery(GL_TIME_ELAPSED_EXT);
        s_glt.state[s_glt.cur] = 0;  // result discarded
        s_glt.cur = -1;
        s_glt.next++;
    }
}

__attribute__((visibility("default")))
int spyder_gles_gpu_timer_poll(double* outMs, int max) {
    if (!s_glt.ok) return 0;
    GLint disjoint = 0;
    glGetIntegerv(GL_GPU_DISJOINT_EXT, &disjoint);
    int n = 0;
    for (uint32_t k = 0; k < SPYDER_GLT_SLOTS; ++k) {
        const int slot = (int)((s_glt.next + k) % SPYDER_GLT_SLOTS);
        if (s_glt.state[slot] != 2) continue;
        GLuint avail = 0;
        glGetQueryObjectuiv(s_glt.q[slot], GL_QUERY_RESULT_AVAILABLE, &avail);
        if (!avail) continue;
        GLuint64 ns = 0;
        s_glt.getU64(s_glt.q[slot], GL_QUERY_RESULT, &ns);
        s_glt.state[slot] = 0;
        if (!disjoint && n < max) outMs[n++] = (double)ns / 1e6;
    }
    return n;
}
