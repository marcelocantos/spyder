// Artificial player GPU load for stream performance attribution (ge 🎯T220).
// A fullscreen triangle into an offscreen target whose fragment shader spins
// u_load.x iterations of dependent trig per pixel. Debug-only: drawn only
// when SPYDER_PERF_GPU_LOAD (or the perf_gpu_load intent extra) is set, so
// the classifier can be shown to say player-render-bound.

@vs vs
out vec2 v_pos;

void main() {
    vec2 p = vec2(float((gl_VertexIndex << 1) & 2), float(gl_VertexIndex & 2));
    v_pos = p;
    gl_Position = vec4(p * 2.0 - 1.0, 0.0, 1.0);
}
@end

@fs fs
layout(binding=0) uniform fs_params {
    vec4 u_load; // x: iterations per pixel
};

in vec2 v_pos;
out vec4 frag_color;

void main() {
    vec2 a = v_pos;
    int n = int(u_load.x);
    for (int i = 0; i < n; ++i) {
        a = vec2(sin(a.y * 1.7 + a.x), cos(a.x * 1.3 - a.y)) + v_pos;
    }
    frag_color = vec4(fract(a), 0.0, 1.0);
}
@end

@program perf_load vs fs
