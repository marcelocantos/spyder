package com.spyder.player;

import android.app.Activity;
import android.content.Context;
import android.content.SharedPreferences;
import android.content.pm.PackageManager;
import android.os.Build;
import android.util.Log;

/**
 * Android 17 local network protection for the pigeon LAN path.
 *
 * <p>From Android 17 (API 37) traffic to the local network needs
 * {@code android.permission.ACCESS_LOCAL_NETWORK}, a runtime permission in
 * the NEARBY_DEVICES group (the system prompt reads "Nearby devices"). A
 * blocked UDP send fails with EPERM, so pigeon's LAN dial to spyder reports
 * "send failed". NEARBY_WIFI_DEVICES is not needed: it was only Android 16's
 * opt-in stand-in, and granting either one grants the group.
 *
 * <p>Policy: ask once, at launch, before the first pigeon connect. The
 * session never waits for the answer: it starts on the relay and the player
 * reconnects for the LAN path once the permission is granted (PigeonLink /
 * player_pigeon.cpp). A denial is remembered and the player does not ask on
 * later launches; the user can grant it under Settings, and spyder grants it
 * with {@code pm grant} when it installs or launches the player. A later
 * grant clears the remembered denial.
 *
 * <p>State constants match spyder::localnet::Access (LocalNetwork.h).
 */
final class LocalNetworkAccess {
    static final String PERMISSION = "android.permission.ACCESS_LOCAL_NETWORK";
    // Android 17; Build.VERSION_CODES has no name for it at compileSdk 35.
    static final int FIRST_ENFORCING_SDK = 37;
    // Distinct from SDL's request codes, which count up from 0.
    static final int REQUEST_CODE = 0x4C4E;

    static final int GRANTED = 0;
    static final int PENDING = 1;
    static final int DENIED = 2;
    static final int NOT_GRANTED = 3;

    private static final String TAG = "SpyderPlayer";
    private static final String PREFS = "local_network";
    private static final String KEY_DENIED = "denied";

    private static volatile boolean sPending = false;
    private static volatile boolean sDenied = false;

    private LocalNetworkAccess() {}

    private static boolean held(Context c) {
        return Build.VERSION.SDK_INT < FIRST_ENFORCING_SDK
            || c.checkSelfPermission(PERMISSION) == PackageManager.PERMISSION_GRANTED;
    }

    private static SharedPreferences prefs(Context c) {
        return c.getSharedPreferences(PREFS, Context.MODE_PRIVATE);
    }

    /** Called from onCreate: show the system prompt unless held, pending or denied before. */
    static void requestIfNeeded(Activity a) {
        if (held(a)) {
            if (prefs(a).getBoolean(KEY_DENIED, false)) {
                prefs(a).edit().remove(KEY_DENIED).apply();
            }
            return;
        }
        if (prefs(a).getBoolean(KEY_DENIED, false)) {
            sDenied = true;
            Log.i(TAG, "local network: permission denied earlier; not asking again "
                + "(Settings > Apps > Spyder Player > Permissions > Nearby devices)");
            return;
        }
        if (sPending) return;
        sPending = true;
        Log.i(TAG, "local network: requesting " + PERMISSION);
        a.requestPermissions(new String[]{PERMISSION}, REQUEST_CODE);
    }

    /** Returns true when the result was this class's request. */
    static boolean onRequestPermissionsResult(Activity a, int requestCode, int[] grantResults) {
        if (requestCode != REQUEST_CODE) return false;
        sPending = false;
        if (grantResults.length == 0) {
            // The request was cancelled (no answer): ask again next launch.
            Log.i(TAG, "local network: permission request cancelled");
            return true;
        }
        final boolean granted = grantResults[0] == PackageManager.PERMISSION_GRANTED;
        sDenied = !granted;
        if (granted) {
            prefs(a).edit().remove(KEY_DENIED).apply();
        } else {
            prefs(a).edit().putBoolean(KEY_DENIED, true).apply();
        }
        Log.i(TAG, "local network: permission " + (granted ? "granted" : "denied"));
        return true;
    }

    /** Current state; cheap enough for native to poll a few times a second. */
    static int state(Context c) {
        if (held(c)) return GRANTED;
        if (sPending) return PENDING;
        if (sDenied) return DENIED;
        return NOT_GRANTED;
    }
}
