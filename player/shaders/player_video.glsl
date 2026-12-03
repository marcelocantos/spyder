// Spyder player H.264 video-quad presentation shader (🎯T256).
// Supports BGRA (mode=0), NV12 (mode=1), and IYUV (mode=2) inside the same
// sokol_gfx swapchain used by SP2S command-stream replay.

@vs vs
layout(binding=0) uniform vs_params {
    vec4 u_rect; // (ndcX0, ndcY0, ndcX1, ndcY1)
    vec4 u_uv;   // (rot90, 0, 0, 0)
};

out vec2 v_uv;

void main() {
    // Fullscreen quad via 6 vertices (gl_VertexIndex: 0..5)
    vec2 corners[6] = vec2[6](
        vec2(0.0, 0.0), vec2(1.0, 0.0), vec2(0.0, 1.0),
        vec2(1.0, 0.0), vec2(1.0, 1.0), vec2(0.0, 1.0)
    );
    vec2 c = corners[gl_VertexIndex];
    float x = mix(u_rect.x, u_rect.z, c.x);
    float y = mix(u_rect.y, u_rect.w, c.y);
    gl_Position = vec4(x, y, 0.0, 1.0);
    // Top-down image UV: y=1 in NDC (top) -> v=0
    vec2 uv = vec2(c.x, 1.0 - c.y);
    if (u_uv.x > 0.5) {
        // Rotate -90 deg (portrait stream into landscape glass)
        uv = vec2(1.0 - uv.y, uv.x);
    }
    v_uv = uv;
}
@end

@fs fs
layout(binding=1) uniform fs_params {
    vec4 u_mode; // x: 0=BGRA/RGBA, 1=NV12, 2=IYUV
};

layout(binding=0) uniform texture2D tex0;
layout(binding=1) uniform texture2D tex1;
layout(binding=2) uniform texture2D tex2;
layout(binding=0) uniform sampler smp;

in vec2 v_uv;
out vec4 frag_color;

void main() {
    if (u_mode.x < 0.5) {
        frag_color = vec4(texture(sampler2D(tex0, smp), v_uv).rgb, 1.0);
    } else {
        float y = texture(sampler2D(tex0, smp), v_uv).r;
        float u, v;
        if (u_mode.x < 1.5) {
            vec2 uv = texture(sampler2D(tex1, smp), v_uv).rg;
            u = uv.x;
            v = uv.y;
        } else {
            u = texture(sampler2D(tex1, smp), v_uv).r;
            v = texture(sampler2D(tex2, smp), v_uv).r;
        }
        // Video-range BT.709 YUV -> RGB
        float cy = (y - 16.0 / 255.0) * (255.0 / 219.0);
        float cu = u - 0.5;
        float cv = v - 0.5;
        float r = cy + 1.5748 * cv;
        float g = cy - 0.1873 * cu - 0.4681 * cv;
        float b = cy + 1.8556 * cu;
        frag_color = vec4(clamp(vec3(r, g, b), 0.0, 1.0), 1.0);
    }
}
@end

@program player_video vs fs
