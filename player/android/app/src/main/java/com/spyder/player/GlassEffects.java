// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Glass effects on the Android player (🎯T219.2 / 🎯T219.5). Called from
// native (player/src/GlassEffects_android.cpp) with the player activity.
// Open-URL and the clipboard go through SDL (ACTION_VIEW, ClipboardManager).
package com.spyder.player;

import android.app.Activity;
import android.app.AlertDialog;
import android.content.Context;
import android.content.Intent;
import android.os.Build;
import android.os.VibrationEffect;
import android.os.Vibrator;
import android.os.VibratorManager;
import android.view.HapticFeedbackConstants;
import android.view.View;

public final class GlassEffects {
    private GlassEffects() {}

    // Wire-stable haptic styles (player/include/wire/Protocol.h kGlassHaptic*).
    private static final int IMPACT_LIGHT = 1;
    private static final int IMPACT_MEDIUM = 2;
    private static final int IMPACT_HEAVY = 3;
    private static final int IMPACT_SOFT = 4;
    private static final int IMPACT_RIGID = 5;
    private static final int NOTIFY_SUCCESS = 6;
    private static final int NOTIFY_WARNING = 7;
    private static final int NOTIFY_ERROR = 8;

    /** Plays one haptic; returns how it was played (for the native log). */
    public static String haptic(final Activity activity, final int style) {
        Vibrator v = null;
        if (Build.VERSION.SDK_INT >= 31) {
            VibratorManager vm = activity.getSystemService(VibratorManager.class);
            if (vm != null) v = vm.getDefaultVibrator();
        } else {
            v = (Vibrator) activity.getSystemService(Context.VIBRATOR_SERVICE);
        }
        if (v != null && v.hasVibrator()) {
            try {
                if (Build.VERSION.SDK_INT >= 29) {
                    int effect;
                    String name;
                    switch (style) {
                        case IMPACT_LIGHT:
                        case IMPACT_SOFT:
                            effect = VibrationEffect.EFFECT_TICK; name = "EFFECT_TICK"; break;
                        case IMPACT_HEAVY:
                        case NOTIFY_ERROR:
                            effect = VibrationEffect.EFFECT_HEAVY_CLICK; name = "EFFECT_HEAVY_CLICK"; break;
                        case NOTIFY_SUCCESS:
                        case NOTIFY_WARNING:
                            effect = VibrationEffect.EFFECT_DOUBLE_CLICK; name = "EFFECT_DOUBLE_CLICK"; break;
                        case IMPACT_MEDIUM:
                        case IMPACT_RIGID:
                            effect = VibrationEffect.EFFECT_CLICK; name = "EFFECT_CLICK"; break;
                        default:
                            effect = VibrationEffect.EFFECT_TICK; name = "EFFECT_TICK"; break;
                    }
                    v.vibrate(VibrationEffect.createPredefined(effect));
                    return "Vibrator " + name;
                }
                final long ms = style == IMPACT_HEAVY ? 40 : 15;
                v.vibrate(VibrationEffect.createOneShot(ms, VibrationEffect.DEFAULT_AMPLITUDE));
                return "Vibrator one-shot " + ms + " ms";
            } catch (SecurityException e) {
                // No VIBRATE permission: fall through to view feedback.
            }
        }
        final int constant;
        switch (style) {
            case NOTIFY_SUCCESS: constant = Build.VERSION.SDK_INT >= 30
                    ? HapticFeedbackConstants.CONFIRM : HapticFeedbackConstants.VIRTUAL_KEY; break;
            case NOTIFY_ERROR:
            case NOTIFY_WARNING: constant = Build.VERSION.SDK_INT >= 30
                    ? HapticFeedbackConstants.REJECT : HapticFeedbackConstants.LONG_PRESS; break;
            case IMPACT_HEAVY: constant = HapticFeedbackConstants.LONG_PRESS; break;
            default: constant = HapticFeedbackConstants.CLOCK_TICK; break;
        }
        final View decor = activity.getWindow().getDecorView();
        activity.runOnUiThread(() -> decor.performHapticFeedback(constant));
        return (v == null || !v.hasVibrator())
                ? "View.performHapticFeedback (device has no vibrator)"
                : "View.performHapticFeedback";
    }

    /** Opens the ACTION_SEND chooser with text and/or url. */
    public static boolean share(final Activity activity, final String text, final String url) {
        final String body;
        if (text == null || text.isEmpty()) body = url == null ? "" : url;
        else if (url == null || url.isEmpty()) body = text;
        else body = text + " " + url;
        if (body.isEmpty()) return false;
        activity.runOnUiThread(() -> {
            Intent send = new Intent(Intent.ACTION_SEND);
            send.setType("text/plain");
            send.putExtra(Intent.EXTRA_TEXT, body);
            try {
                activity.startActivity(Intent.createChooser(send, null));
            } catch (RuntimeException e) {
                android.util.Log.w("SpyderPlayer", "GlassEffects share: " + e);
            }
        });
        return true;
    }

    /**
     * Store review prompt stand-in. Google Play's in-app review only works
     * for an app installed from its own Play listing, and this generic player
     * is not the game, so a clearly labelled dialog appears instead.
     */
    public static boolean reviewStandIn(final Activity activity) {
        activity.runOnUiThread(() -> {
            try {
                new AlertDialog.Builder(activity,
                        android.R.style.Theme_DeviceDefault_Dialog_Alert)
                    .setTitle("Store review prompt (stand-in)")
                    .setMessage("The streamed game asked for a store review.\n\n"
                        + "In the game's own store build, Google Play's in-app review "
                        + "sheet appears here. This development player cannot show it, "
                        + "so this stand-in is shown instead.")
                    .setPositiveButton("OK", null)
                    .show();
            } catch (RuntimeException e) {
                android.util.Log.w("SpyderPlayer", "GlassEffects review stand-in: " + e);
            }
        });
        return true;
    }
}
