package com.spyder.player;

import android.app.Activity;
import android.content.Intent;
import android.graphics.Color;
import android.graphics.Typeface;
import android.system.Os;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.ViewGroup;
import android.widget.FrameLayout;
import android.widget.TextView;

import java.lang.ref.WeakReference;

/**
 * ge 🎯T220 stream performance attribution, Android side.
 *
 * <p>{@link #readExtras} maps the launch extras onto the environment the
 * native player reads (it runs in onCreate, before the SDL thread starts):
 * <ul>
 *   <li>{@code perf_overlay=1} → SPYDER_PERF_OVERLAY (show the overlay)</li>
 *   <li>{@code perf_gpu_load=N} → SPYDER_PERF_GPU_LOAD (artificial GPU load)</li>
 *   <li>{@code perf_target_fps=N} → SPYDER_PERF_TARGET_FPS (healthy rate)</li>
 * </ul>
 * {@link #show} is called from native once a second with the overlay text.
 */
public final class PerfOverlay {
    private static volatile WeakReference<Activity> sActivity = new WeakReference<>(null);
    private static TextView sView;  // UI thread only

    private PerfOverlay() {}

    public static void readExtras(Activity activity, Intent intent) {
        sActivity = new WeakReference<>(activity);
        if (intent == null) return;
        setenvFromExtra(intent, "perf_overlay", "SPYDER_PERF_OVERLAY");
        setenvFromExtra(intent, "perf_gpu_load", "SPYDER_PERF_GPU_LOAD");
        setenvFromExtra(intent, "perf_target_fps", "SPYDER_PERF_TARGET_FPS");
    }

    private static void setenvFromExtra(Intent intent, String extra, String env) {
        String v = intent.getStringExtra(extra);
        if (v == null || v.isEmpty()) return;
        try {
            Os.setenv(env, v, true);
        } catch (Exception e) {
            android.util.Log.w("SpyderPlayer", "PerfOverlay: setenv " + env + ": " + e);
        }
    }

    /** Called from native (PerfOverlay_android.cpp) about once a second. */
    public static void show(final String text) {
        final Activity a = sActivity.get();
        if (a == null) return;
        a.runOnUiThread(() -> {
            if (sView == null) {
                TextView tv = new TextView(a);
                tv.setTypeface(Typeface.MONOSPACE);
                tv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
                tv.setTextColor(Color.WHITE);
                tv.setBackgroundColor(0xA0000000);
                int pad = (int) TypedValue.applyDimension(
                    TypedValue.COMPLEX_UNIT_DIP, 6, a.getResources().getDisplayMetrics());
                tv.setPadding(pad, pad, pad, pad);
                FrameLayout.LayoutParams lp = new FrameLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT,
                    Gravity.TOP | Gravity.START);
                a.addContentView(tv, lp);
                sView = tv;
            }
            sView.setText(text);
        });
    }
}
