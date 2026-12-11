package com.spyder.player;

import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import android.util.Base64;
import android.graphics.Insets;
import android.media.AudioAttributes;
import android.media.AudioFocusRequest;
import android.media.AudioManager;
import android.hardware.Sensor;
import android.hardware.SensorManager;
import android.os.Bundle;
import android.os.Looper;
import android.view.View;
import android.view.WindowInsets;
import android.view.WindowInsetsController;
import org.libsdl.app.SDLActivity;

import java.nio.ByteBuffer;
import java.security.KeyStore;
import java.util.concurrent.CountDownLatch;
import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;
import java.util.concurrent.TimeUnit;

public class PlayerActivity extends SDLActivity {
    // Holds the stream_addr (or legacy stream_addr) intent extra so native code
    // can retrieve it via JNI. Set before SDL's native thread starts; cleared
    // after first read.
    private static volatile String sStreamAddr = null;
    // Optional server catalogue name (default native: "tiltbuggy").
    private static volatile String sServerName = null;
    // Optional forced sokol backend ("gles" / "vulkan"); null = probe decides.
    private static volatile String sRenderBackend = null;

    // 🎯T93.3 pigeon launch extras (pigeon_token, pigeon_auto_confirm,
    // pigeon_relay, pigeon_forget). Read once by native, like stream_addr.
    private static volatile String sPigeonToken = null;
    private static volatile boolean sPigeonAutoConfirm = false;
    private static volatile String sPigeonRelay = null;
    private static volatile boolean sPigeonForget = false;
    private static volatile boolean sPigeonInsecure = false;
    private static volatile Context sAppContext = null;

    // Display-cutout-only insets {left, right, top, bottom} px — drawSafe.
    // Pixel with no punch-hole stays {0,0,0,0} so drawSafe == full surface.
    private volatile int[] cutoutInsets = new int[]{0, 0, 0, 0};

    // ge 🎯T218: the streamed game's audio plays here, so the glass holds
    // audio focus while resumed. Focus changes (a call, another media app)
    // go to native, which silences playback and tells the server to pause.
    private AudioManager audioManager;
    private AudioFocusRequest audioFocusRequest;

    // 🎯T219.1 Fused attitude for ge tilt parallax over the stream. Native
    // (Attitude_android.cpp) starts it only when the session asks; it then
    // follows onPause / onResume. Null until the first sample.
    private SensorManager sensorManager;
    private Sensor gameRotationVector;
    private volatile int attitudePeriodUs = 0;  // 0 = not requested
    private volatile float[] attitude = null;
    private final android.hardware.SensorEventListener attitudeListener =
        new android.hardware.SensorEventListener() {
            @Override
            public void onSensorChanged(android.hardware.SensorEvent ev) {
                float qx = ev.values[0], qy = ev.values[1], qz = ev.values[2];
                float qw;
                if (ev.values.length > 3) {
                    qw = ev.values[3];
                } else {
                    float ss = qx * qx + qy * qy + qz * qz;
                    qw = ss < 1f ? (float) Math.sqrt(1f - ss) : 0f;
                }
                attitude = new float[]{qx, qy, qz, qw};
            }
            @Override
            public void onAccuracyChanged(Sensor sensor, int accuracy) { }
        };

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        // Read intent extra before super.onCreate() loads native libraries
        // and starts the SDL thread — available when SDL_main runs.
        Intent intent = getIntent();
        if (intent != null) {
            String addr = intent.getStringExtra("stream_addr");
            if (addr == null || addr.isEmpty()) {
                addr = intent.getStringExtra("stream_addr"); // legacy alias
            }
            if (addr != null && !addr.isEmpty()) {
                sStreamAddr = addr;
            }
            String name = intent.getStringExtra("server_name");
            if (name != null && !name.isEmpty()) {
                sServerName = name;
            }
            String backend = intent.getStringExtra("render_backend");
            sRenderBackend = (backend != null && !backend.isEmpty()) ? backend : null;
            String token = intent.getStringExtra("pigeon_token");
            if (token != null && !token.isEmpty()) sPigeonToken = token;
            sPigeonAutoConfirm = truthy(intent.getStringExtra("pigeon_auto_confirm"))
                || intent.getBooleanExtra("pigeon_auto_confirm", false);
            String relay = intent.getStringExtra("pigeon_relay");
            if (relay != null && !relay.isEmpty()) sPigeonRelay = relay;
            sPigeonForget = truthy(intent.getStringExtra("pigeon_forget"));
            // Development relays with a self-signed certificate only.
            sPigeonInsecure = truthy(intent.getStringExtra("pigeon_insecure"));
        }
        PerfOverlay.readExtras(this, intent);  // ge 🎯T220 perf_* extras → env
        setenvFromSpyderExtras(intent);
        sAppContext = getApplicationContext();
        super.onCreate(savedInstanceState);
        audioManager = (AudioManager) getSystemService(Context.AUDIO_SERVICE);
        audioFocusRequest = new AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN)
            .setAudioAttributes(new AudioAttributes.Builder()
                .setUsage(AudioAttributes.USAGE_GAME)
                .setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION)
                .build())
            .setOnAudioFocusChangeListener(PlayerActivity::nativeOnAudioFocusChange)
            .build();
        getWindow().getDecorView().setOnApplyWindowInsetsListener((v, ins) -> {
            Insets c = ins.getInsets(WindowInsets.Type.displayCutout());
            cutoutInsets = new int[]{c.left, c.right, c.top, c.bottom};
            return ins;
        });
        // Android 17: pigeon's LAN path needs ACCESS_LOCAL_NETWORK. Ask now,
        // before the first connect; the session does not wait for the answer.
        LocalNetworkAccess.requestIfNeeded(this);
    }

    // A string extra named SPYDER_* becomes that environment variable for
    // native code (launch_player's touch_probe and parity_seq, ge 🎯T128.11
    // and 🎯T204.8): spyder's Android launch passes env as --es extras.
    private static void setenvFromSpyderExtras(Intent intent) {
        if (intent == null || intent.getExtras() == null) return;
        for (String key : intent.getExtras().keySet()) {
            if (!key.startsWith("SPYDER_")) continue;
            String v = intent.getStringExtra(key);
            if (v == null) continue;
            try {
                android.system.Os.setenv(key, v, true);
            } catch (android.system.ErrnoException e) {
                android.util.Log.w("SpyderPlayer", "setenv " + key + ": " + e);
            }
        }
    }

    @Override
    protected void onResume() {
        super.onResume();
        if (audioManager != null && audioFocusRequest != null
                && audioManager.requestAudioFocus(audioFocusRequest)
                    == AudioManager.AUDIOFOCUS_REQUEST_GRANTED) {
            nativeOnAudioFocusChange(AudioManager.AUDIOFOCUS_GAIN);
        }
        registerAttitude();  // 🎯T219.1
    }

    @Override
    protected void onPause() {
        super.onPause();
        // Backgrounding already silences playback; release focus so other
        // apps' audio is not ducked by an invisible player.
        if (audioManager != null && audioFocusRequest != null) {
            audioManager.abandonAudioFocusRequest(audioFocusRequest);
        }
        if (sensorManager != null) sensorManager.unregisterListener(attitudeListener);  // 🎯T219.1
    }

    /** ge 🎯T218 — native: player/src/AudioFocus_android.cpp. */
    private static native void nativeOnAudioFocusChange(int focusChange);

    /** 🎯T219.1: start TYPE_GAME_ROTATION_VECTOR at about {@code hz} (native). */
    public void startAttitude(int hz) {
        attitudePeriodUs = 1000000 / Math.max(1, hz);
        registerAttitude();
    }

    /** 🎯T219.1: stop the attitude sensor (native). */
    public void stopAttitude() {
        attitudePeriodUs = 0;
        if (sensorManager != null) sensorManager.unregisterListener(attitudeListener);
        attitude = null;
    }

    /** 🎯T219.1: latest attitude {x, y, z, w}, or null before the first sample. */
    public float[] getAttitude() { return attitude; }

    private void registerAttitude() {
        if (attitudePeriodUs <= 0) return;
        if (sensorManager == null) {
            sensorManager = (SensorManager) getSystemService(Context.SENSOR_SERVICE);
            gameRotationVector = sensorManager == null ? null
                : sensorManager.getDefaultSensor(Sensor.TYPE_GAME_ROTATION_VECTOR);
        }
        if (sensorManager != null && gameRotationVector != null) {
            sensorManager.registerListener(attitudeListener, gameRotationVector,
                attitudePeriodUs);
        }
    }

    @Override
    public void onRequestPermissionsResult(int requestCode, String[] permissions, int[] grantResults) {
        if (!LocalNetworkAccess.onRequestPermissionsResult(this, requestCode, grantResults)) {
            super.onRequestPermissionsResult(requestCode, permissions, grantResults);
        }
    }

    /** spyder::localnet::Access as an int. Native: LocalNetwork_android.cpp. */
    public int getLocalNetworkState() { return LocalNetworkAccess.state(this); }

    /** Cutouts only (not status/nav/gesture). Native: CutoutInsets_android.cpp. */
    public int[] getDisplayCutoutInsets() { return cutoutInsets; }

    // Called from native (JNI) to retrieve the intent-supplied relay address.
    // Returns e.g. "192.168.1.100:3030" or null if absent.
    // Clears after first read so it does not persist across Activity restarts.
    public static String getStreamAddr() {
        String addr = sStreamAddr;
        sStreamAddr = null;
        return addr;
    }

    /** Optional catalogue name for /ws/wire?preference=… (null → native default). */
    public static String getServerName() {
        String name = sServerName;
        sServerName = null;
        return name;
    }

    /**
     * 🎯T256.3: forced sokol backend from the {@code render_backend} intent
     * extra ("gles" or "vulkan"), or null to let the Vulkan probe decide.
     * Native: SokolSurface_android.cpp.
     */
    public static String getRenderBackend() {
        return sRenderBackend;
    }

    private static boolean truthy(String v) {
        return v != null && (v.equals("1") || v.equalsIgnoreCase("true") || v.equalsIgnoreCase("yes"));
    }

    /** 🎯T93.3: pigeon pairing token from the intent (single use; cleared on read). */
    public static String getPigeonToken() {
        String t = sPigeonToken;
        sPigeonToken = null;
        return t;
    }
    public static boolean getPigeonAutoConfirm() { return sPigeonAutoConfirm; }
    public static String getPigeonRelay() { return sPigeonRelay; }
    public static boolean getPigeonForget() { return sPigeonForget; }
    public static boolean getPigeonInsecure() { return sPigeonInsecure; }

    // ── 🎯T93.3 secret store: AES-GCM under an Android Keystore key; the
    // ciphertext (iv || ct, base64) lives in private SharedPreferences. ──
    private static final String SECRET_KEY_ALIAS = "spyder-pigeon-secrets";
    private static final String SECRET_PREFS = "pigeon_secrets";
    private static final int GCM_IV_BYTES = 12;
    private static final int GCM_TAG_BITS = 128;

    private static SecretKey secretKey() throws Exception {
        KeyStore ks = KeyStore.getInstance("AndroidKeyStore");
        ks.load(null);
        if (ks.containsAlias(SECRET_KEY_ALIAS)) {
            return ((KeyStore.SecretKeyEntry) ks.getEntry(SECRET_KEY_ALIAS, null)).getSecretKey();
        }
        KeyGenerator kg = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
        kg.init(new KeyGenParameterSpec.Builder(SECRET_KEY_ALIAS,
                KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
            .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setKeySize(256)
            .build());
        return kg.generateKey();
    }

    private static SharedPreferences secretPrefs() {
        Context c = sAppContext;
        return c == null ? null : c.getSharedPreferences(SECRET_PREFS, Context.MODE_PRIVATE);
    }

    public static byte[] secretLoad(String key) {
        try {
            SharedPreferences p = secretPrefs();
            String b64 = p == null ? null : p.getString(key, null);
            if (b64 == null) return null;
            byte[] blob = Base64.decode(b64, Base64.NO_WRAP);
            Cipher c = Cipher.getInstance("AES/GCM/NoPadding");
            c.init(Cipher.DECRYPT_MODE, secretKey(),
                   new GCMParameterSpec(GCM_TAG_BITS, blob, 0, GCM_IV_BYTES));
            return c.doFinal(blob, GCM_IV_BYTES, blob.length - GCM_IV_BYTES);
        } catch (Exception e) {
            android.util.Log.w("SpyderPlayer", "secretLoad " + key + ": " + e);
            return null;
        }
    }

    public static boolean secretSave(String key, byte[] value) {
        try {
            SharedPreferences p = secretPrefs();
            if (p == null) return false;
            Cipher c = Cipher.getInstance("AES/GCM/NoPadding");
            c.init(Cipher.ENCRYPT_MODE, secretKey());
            byte[] iv = c.getIV();
            byte[] ct = c.doFinal(value);
            byte[] blob = ByteBuffer.allocate(iv.length + ct.length).put(iv).put(ct).array();
            return p.edit().putString(key, Base64.encodeToString(blob, Base64.NO_WRAP)).commit();
        } catch (Exception e) {
            android.util.Log.w("SpyderPlayer", "secretSave " + key + ": " + e);
            return false;
        }
    }

    public static void secretErase(String key) {
        SharedPreferences p = secretPrefs();
        if (p != null) p.edit().remove(key).commit();
    }

    /** @deprecated Use {@link #getStreamAddr()}; kept for any old native stubs. */
    public static String getGedAddr() {
        return getStreamAddr();
    }

    /**
     * 🎯T154: apply SessionConfig.immersive on the stream viewer.
     * Part of SessionConfig application — runs before DeviceInfo is measured.
     * Blocks until bars are hidden/shown and a layout/insets pass has run so
     * the first surface snapshot is already the configured one.
     */
    public void applyImmersive(final boolean enabled) {
        final CountDownLatch done = new CountDownLatch(1);
        final Runnable apply = () -> {
            try {
                getWindow().setDecorFitsSystemWindows(!enabled);
                WindowInsetsController c = getWindow().getInsetsController();
                if (c != null) {
                    if (enabled) {
                        c.hide(WindowInsets.Type.systemBars());
                        c.setSystemBarsBehavior(
                            WindowInsetsController.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE);
                    } else {
                        c.show(WindowInsets.Type.systemBars());
                    }
                }
                final View decor = getWindow().getDecorView();
                decor.requestApplyInsets();
                decor.requestLayout();
                // Two posts: after the next layout, insets are readable.
                decor.post(() -> decor.post(done::countDown));
            } catch (Throwable t) {
                done.countDown();
            }
        };
        if (Looper.myLooper() == Looper.getMainLooper()) {
            apply.run();
        } else {
            runOnUiThread(apply);
        }
        try {
            done.await(2, TimeUnit.SECONDS);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    /** 🎯T219.4 simulated purchase sheet (native: src/IapSheet_android.cpp). */
    public void showIapSheet(int requestId, String title, String message, String buyLabel) {
        IapSheet.show(this, requestId, title, message, buyLabel);
    }

    public void dismissIapSheet(int requestId) { IapSheet.dismiss(this, requestId); }

    @Override
    protected String[] getLibraries() {
        return new String[]{"SDL3", "main"};
    }
}
