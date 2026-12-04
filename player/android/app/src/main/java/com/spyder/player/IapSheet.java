package com.spyder.player;

import android.app.Activity;
import android.app.AlertDialog;
import android.util.SparseArray;

/**
 * 🎯T219.4 The glass's simulated purchase sheet. A streamed ge game asks the
 * player to confirm a purchase; spyder's player is not the game's Play
 * listing, so the sheet is clearly labelled as a simulation and charges
 * nothing. Native: src/IapSheet_android.cpp (via PlayerActivity).
 */
final class IapSheet {
    private static final SparseArray<AlertDialog> sOpen = new SparseArray<>();

    private IapSheet() {}

    /** Buy → nativeResult(id, true); Cancel / back → nativeResult(id, false). */
    static void show(final Activity activity, final int requestId, final String title,
                     final String message, final String buyLabel) {
        activity.runOnUiThread(() -> {
            final boolean[] answered = {false};
            AlertDialog d = new AlertDialog.Builder(activity)
                .setTitle(title)
                .setMessage(message)
                .setPositiveButton(buyLabel, (dlg, which) -> answer(requestId, true, answered))
                .setNegativeButton("Cancel", (dlg, which) -> answer(requestId, false, answered))
                .setOnCancelListener(dlg -> answer(requestId, false, answered))
                .create();
            d.setCanceledOnTouchOutside(false);
            synchronized (sOpen) { sOpen.put(requestId, d); }
            d.show();
        });
    }

    /** The server abandoned the request: close without answering. */
    static void dismiss(final Activity activity, final int requestId) {
        activity.runOnUiThread(() -> {
            AlertDialog d;
            synchronized (sOpen) {
                d = sOpen.get(requestId);
                sOpen.remove(requestId);
            }
            if (d != null) d.dismiss();
        });
    }

    private static void answer(int requestId, boolean bought, boolean[] answered) {
        if (answered[0]) return;
        answered[0] = true;
        synchronized (sOpen) { sOpen.remove(requestId); }
        nativeResult(requestId, bought);
    }

    private static native void nativeResult(int requestId, boolean bought);
}
