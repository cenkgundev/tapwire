package dev.tapwire;

import android.app.UiAutomation;
import android.graphics.Bitmap;
import android.graphics.Canvas;
import android.graphics.PixelFormat;
import android.graphics.Rect;
import android.hardware.display.DisplayManager;
import android.hardware.display.VirtualDisplay;
import android.media.Image;
import android.media.ImageReader;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.IBinder;
import android.view.Surface;

import java.io.ByteArrayOutputStream;
import java.lang.reflect.Constructor;
import java.lang.reflect.Field;
import java.lang.reflect.Method;
import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

/**
 * On-device live frame streamer for TapWire V2.
 *
 * Primary fast path: Hardware VirtualDisplay / SurfaceControl mirror -> ImageReader (RGBA_8888) -> JPEG.
 * Guaranteed fallback (Android 14-17+): UiAutomation.takeScreenshot() driven by accessibility events + periodic refresh.
 */
final class FrameStreamer {

    interface FrameSink {
        void onFramePayload(byte[] payload);
    }

    static final class StartInfo {
        final String backend;
        final int width;
        final int height;
        final int fps;

        StartInfo(String backend, int width, int height, int fps) {
            this.backend = backend;
            this.width = width;
            this.height = height;
            this.fps = fps;
        }

        String toJson() {
            return "{\"backend\":\"" + backend + "\",\"w\":" + width + ",\"h\":" + height + ",\"fps\":" + fps + "}";
        }
    }

    private static final int DEFAULT_MAX_DIM = 768;
    private static final int DEFAULT_QUALITY = 75;
    private static final int DEFAULT_FPS = 15;
    private static final long VD_FIRST_FRAME_TIMEOUT_MS = 600L;
    private static final int VIRTUAL_DISPLAY_FLAG_PUBLIC = 1;
    private static final int VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR = 16;

    private final UiAutomation uiAutomation;
    private final FrameSink sink;
    private final Object stateLock = new Object();
    private final AtomicBoolean streaming = new AtomicBoolean(false);
    private final AtomicInteger frameSeq = new AtomicInteger(0);
    private final AtomicLong lastPushMs = new AtomicLong(0);
    private final AtomicBoolean eventCapturePending = new AtomicBoolean(false);

    // Active stream config
    private volatile int targetW;
    private volatile int targetH;
    private volatile int jpegQuality = DEFAULT_QUALITY;
    private volatile int maxFps = DEFAULT_FPS;
    private volatile long minIntervalMs = 1000L / DEFAULT_FPS;
    private volatile String activeBackend = "";

    // VirtualDisplay fast-path resources
    private HandlerThread vdThread;
    private ImageReader imageReader;
    private VirtualDisplay virtualDisplay;
    private IBinder surfaceControlDisplay;
    private Bitmap reusablePaddedBmp;
    private Bitmap reusableCropBmp;
    private Canvas reusableCropCanvas;

    // UiAutomation fallback resources
    private ScheduledExecutorService fallbackExec;
    private ScheduledFuture<?> periodicTask;

    private volatile CountDownLatch vdFirstFrameLatch;

    // Reusable JPEG output buffer (guarded by encodeLock)
    private final Object encodeLock = new Object();
    private final ByteArrayOutputStream jpegOut = new ByteArrayOutputStream(65536);

    FrameStreamer(UiAutomation uiAutomation, FrameSink sink) {
        this.uiAutomation = uiAutomation;
        this.sink = sink;
    }

    boolean isStreaming() {
        return streaming.get();
    }

    StartInfo start(int reqMaxDim, int reqQuality, int reqMaxFps) {
        synchronized (stateLock) {
            stopLocked();

            int maxDim = reqMaxDim > 0 ? reqMaxDim : DEFAULT_MAX_DIM;
            int quality = (reqQuality >= 1 && reqQuality <= 100) ? reqQuality : DEFAULT_QUALITY;
            int fps = reqMaxFps > 0 ? Math.min(reqMaxFps, 60) : DEFAULT_FPS;

            this.jpegQuality = quality;
            this.maxFps = fps;
            this.minIntervalMs = Math.max(1L, 1000L / fps);
            this.lastPushMs.set(0);
            this.eventCapturePending.set(false);

            DisplayMetricsInfo dm = probeDisplaySize();
            int[] scaled = computeScaledSize(dm.width, dm.height, maxDim);
            this.targetW = scaled[0];
            this.targetH = scaled[1];

            this.streaming.set(true);

            CountDownLatch latch = new CountDownLatch(1);
            this.vdFirstFrameLatch = latch;
            if (tryStartVirtualDisplayLocked(dm.width, dm.height, dm.densityDpi, targetW, targetH)) {
                boolean gotFirstFrame = false;
                try {
                    gotFirstFrame = latch.await(VD_FIRST_FRAME_TIMEOUT_MS, TimeUnit.MILLISECONDS);
                } catch (InterruptedException ie) {
                    Thread.currentThread().interrupt();
                }
                if (gotFirstFrame) {
                    this.activeBackend = "virtual_display";
                    return new StartInfo("virtual_display", targetW, targetH, fps);
                }
                System.err.println("FrameStreamer: VirtualDisplay produced no frame within " + VD_FIRST_FRAME_TIMEOUT_MS + "ms, falling back to UiAutomation");
            }
            this.vdFirstFrameLatch = null;

            // Clean up any partial VD state before starting fallback.
            cleanupVirtualDisplayLocked();
            startUiAutomationFallbackLocked();
            this.activeBackend = "uiautomation";
            return new StartInfo("uiautomation", targetW, targetH, fps);
        }
    }

    void stop() {
        synchronized (stateLock) {
            stopLocked();
        }
    }

    void notifyAccessibilityEvent() {
        if (!streaming.get() || !"uiautomation".equals(activeBackend)) {
            return;
        }
        ScheduledExecutorService exec = this.fallbackExec;
        if (exec == null || exec.isShutdown()) {
            return;
        }
        if (!eventCapturePending.compareAndSet(false, true)) {
            return;
        }
        long elapsed = System.currentTimeMillis() - lastPushMs.get();
        long delay = elapsed >= minIntervalMs ? 0L : (minIntervalMs - elapsed);
        try {
            exec.schedule(() -> {
                eventCapturePending.set(false);
                if (streaming.get()) {
                    captureUiAutomationFrame(false);
                }
            }, delay, TimeUnit.MILLISECONDS);
        } catch (Throwable ignored) {
            eventCapturePending.set(false);
        }
    }

    private void stopLocked() {
        streaming.set(false);
        activeBackend = "";
        eventCapturePending.set(false);

        if (periodicTask != null) {
            periodicTask.cancel(true);
            periodicTask = null;
        }
        if (fallbackExec != null) {
            fallbackExec.shutdownNow();
            fallbackExec = null;
        }
        cleanupVirtualDisplayLocked();
    }

    private void cleanupVirtualDisplayLocked() {
        if (virtualDisplay != null) {
            try {
                virtualDisplay.release();
            } catch (Throwable ignored) {
            }
            virtualDisplay = null;
        }
        if (surfaceControlDisplay != null) {
            try {
                Class<?> sc = Class.forName("android.view.SurfaceControl");
                Method destroy = sc.getMethod("destroyDisplay", IBinder.class);
                destroy.invoke(null, surfaceControlDisplay);
            } catch (Throwable ignored) {
            }
            surfaceControlDisplay = null;
        }
        if (imageReader != null) {
            try {
                imageReader.close();
            } catch (Throwable ignored) {
            }
            imageReader = null;
        }
        if (vdThread != null) {
            try {
                vdThread.quitSafely();
            } catch (Throwable ignored) {
            }
            vdThread = null;
        }
        synchronized (encodeLock) {
            if (reusablePaddedBmp != null && !reusablePaddedBmp.isRecycled()) {
                reusablePaddedBmp.recycle();
            }
            reusablePaddedBmp = null;
            if (reusableCropBmp != null && !reusableCropBmp.isRecycled()) {
                reusableCropBmp.recycle();
            }
            reusableCropBmp = null;
            reusableCropCanvas = null;
        }
    }

    private boolean tryStartVirtualDisplayLocked(int dispW, int dispH, int densityDpi, int w, int h) {
        try {
            vdThread = new HandlerThread("tapwire-stream-vd");
            vdThread.start();
            Handler handler = new Handler(vdThread.getLooper());

            imageReader = ImageReader.newInstance(w, h, PixelFormat.RGBA_8888, 2);
            imageReader.setOnImageAvailableListener(this::onVirtualDisplayImage, handler);
            Surface surface = imageReader.getSurface();

            int flags = VIRTUAL_DISPLAY_FLAG_PUBLIC | VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR;

            // Attempt 1: SurfaceControl.createDisplay("tapwire", false) + projection to layerStack 0
            IBinder scToken = tryCreateSurfaceControlDisplay(dispW, dispH, w, h, surface);
            if (scToken != null) {
                surfaceControlDisplay = scToken;
                return true;
            }

            // Attempt 2: DisplayManagerGlobal.createVirtualDisplay with VirtualDisplayConfig.Builder
            VirtualDisplay vd = tryCreateViaDisplayManagerGlobal(w, h, densityDpi, surface, flags);
            if (vd != null) {
                virtualDisplay = vd;
                return true;
            }

            // Attempt 3: DisplayManager via ActivityThread system context
            vd = tryCreateViaDisplayManager(w, h, densityDpi, surface, flags);
            if (vd != null) {
                virtualDisplay = vd;
                return true;
            }
        } catch (Throwable t) {
            System.err.println("FrameStreamer: VirtualDisplay fast path unavailable (" + t.getClass().getSimpleName() + ": " + t.getMessage() + "), falling back to UiAutomation");
        }
        return false;
    }

    private IBinder tryCreateSurfaceControlDisplay(int dispW, int dispH, int w, int h, Surface surface) {
        try {
            Class<?> sc = Class.forName("android.view.SurfaceControl");
            Method createDisplay = sc.getMethod("createDisplay", String.class, boolean.class);
            IBinder token = (IBinder) createDisplay.invoke(null, "tapwire", false);
            if (token == null) {
                return null;
            }
            try {
                Method openTx = sc.getMethod("openTransaction");
                Method setSurface = sc.getMethod("setDisplaySurface", IBinder.class, Surface.class);
                Method setProj = sc.getMethod("setDisplayProjection", IBinder.class, int.class, Rect.class, Rect.class);
                Method setLayer = sc.getMethod("setDisplayLayerStack", IBinder.class, int.class);
                Method closeTx = sc.getMethod("closeTransaction");

                openTx.invoke(null);
                try {
                    setSurface.invoke(null, token, surface);
                    setProj.invoke(null, token, 0, new Rect(0, 0, dispW, dispH), new Rect(0, 0, w, h));
                    setLayer.invoke(null, token, 0);
                } finally {
                    closeTx.invoke(null);
                }
                return token;
            } catch (Throwable inner) {
                try {
                    sc.getMethod("destroyDisplay", IBinder.class).invoke(null, token);
                } catch (Throwable ignored) {
                }
                return null;
            }
        } catch (Throwable ignored) {
            return null;
        }
    }

    private VirtualDisplay tryCreateViaDisplayManagerGlobal(int w, int h, int densityDpi, Surface surface, int flags) {
        try {
            Class<?> dmgClass = Class.forName("android.hardware.display.DisplayManagerGlobal");
            Object dmg = dmgClass.getMethod("getInstance").invoke(null);
            if (dmg == null) {
                return null;
            }

            Class<?> builderClass = Class.forName("android.hardware.display.VirtualDisplayConfig$Builder");
            Constructor<?> builderCtor = builderClass.getConstructor(String.class, int.class, int.class, int.class);
            Object builder = builderCtor.newInstance("tapwire", w, h, densityDpi);
            builderClass.getMethod("setSurface", Surface.class).invoke(builder, surface);
            builderClass.getMethod("setFlags", int.class).invoke(builder, flags);
            Object config = builderClass.getMethod("build").invoke(builder);

            for (Method m : dmgClass.getDeclaredMethods()) {
                if (!"createVirtualDisplay".equals(m.getName())) {
                    continue;
                }
                Class<?>[] params = m.getParameterTypes();
                if (params.length == 5 && params[2].isInstance(config)) {
                    m.setAccessible(true);
                    Object res = m.invoke(dmg, null, null, config, null, null);
                    if (res instanceof VirtualDisplay) {
                        return (VirtualDisplay) res;
                    }
                }
            }
        } catch (Throwable ignored) {
        }
        return null;
    }

    private VirtualDisplay tryCreateViaDisplayManager(int w, int h, int densityDpi, Surface surface, int flags) {
        try {
            Class<?> atClass = Class.forName("android.app.ActivityThread");
            Object at = atClass.getMethod("currentActivityThread").invoke(null);
            if (at == null) {
                at = atClass.getMethod("systemMain").invoke(null);
            }
            if (at == null) {
                return null;
            }
            Object ctx = atClass.getMethod("getSystemContext").invoke(at);
            if (ctx == null) {
                return null;
            }
            Method getSysSvc = ctx.getClass().getMethod("getSystemService", Class.class);
            DisplayManager dm = (DisplayManager) getSysSvc.invoke(ctx, DisplayManager.class);
            if (dm == null) {
                return null;
            }
            return dm.createVirtualDisplay("tapwire", w, h, densityDpi, surface, flags);
        } catch (Throwable ignored) {
            return null;
        }
    }

    private void onVirtualDisplayImage(ImageReader reader) {
        Image image = null;
        try {
            image = reader.acquireLatestImage();
            if (image == null || !streaming.get()) {
                return;
            }
            long now = System.currentTimeMillis();
            long prev = lastPushMs.get();
            if (prev > 0 && (now - prev) < minIntervalMs) {
                return;
            }

            int width = image.getWidth();
            int height = image.getHeight();
            Image.Plane[] planes = image.getPlanes();
            if (planes == null || planes.length == 0) {
                return;
            }
            Image.Plane plane = planes[0];
            ByteBuffer buffer = plane.getBuffer();
            int pixelStride = plane.getPixelStride();
            int rowStride = plane.getRowStride();
            if (pixelStride <= 0) {
                return;
            }
            int rowPadding = rowStride - pixelStride * width;
            int paddedWidth = width + (rowPadding / pixelStride);

            byte[] payload;
            synchronized (encodeLock) {
                if (reusablePaddedBmp == null
                        || reusablePaddedBmp.isRecycled()
                        || reusablePaddedBmp.getWidth() != paddedWidth
                        || reusablePaddedBmp.getHeight() != height) {
                    if (reusablePaddedBmp != null && !reusablePaddedBmp.isRecycled()) {
                        reusablePaddedBmp.recycle();
                    }
                    reusablePaddedBmp = Bitmap.createBitmap(paddedWidth, height, Bitmap.Config.ARGB_8888);
                }
                buffer.rewind();
                reusablePaddedBmp.copyPixelsFromBuffer(buffer);

                Bitmap toEncode;
                if (paddedWidth == width) {
                    toEncode = reusablePaddedBmp;
                } else {
                    if (reusableCropBmp == null
                            || reusableCropBmp.isRecycled()
                            || reusableCropBmp.getWidth() != width
                            || reusableCropBmp.getHeight() != height) {
                        if (reusableCropBmp != null && !reusableCropBmp.isRecycled()) {
                            reusableCropBmp.recycle();
                        }
                        reusableCropBmp = Bitmap.createBitmap(width, height, Bitmap.Config.ARGB_8888);
                        reusableCropCanvas = new Canvas(reusableCropBmp);
                    }
                    reusableCropCanvas.drawBitmap(reusablePaddedBmp,
                            new Rect(0, 0, width, height),
                            new Rect(0, 0, width, height),
                            null);
                    toEncode = reusableCropBmp;
                }

                payload = encodeFramePayloadLocked(toEncode, width, height, now);
            }

            if (payload != null && streaming.get()) {
                lastPushMs.set(now);
                CountDownLatch latch = this.vdFirstFrameLatch;
                if (latch != null) {
                    latch.countDown();
                }
                sink.onFramePayload(payload);
            }
        } catch (Throwable t) {
            System.err.println("FrameStreamer VD frame error: " + t.getMessage());
        } finally {
            if (image != null) {
                try {
                    image.close();
                } catch (Throwable ignored) {
                }
            }
        }
    }

    private void startUiAutomationFallbackLocked() {
        fallbackExec = Executors.newSingleThreadScheduledExecutor(r -> {
            Thread t = new Thread(r, "tapwire-stream-uiauto");
            t.setDaemon(true);
            return t;
        });

        // (a) Immediate initial frame on stream start.
        fallbackExec.execute(() -> {
            if (streaming.get()) {
                captureUiAutomationFrame(true);
            }
        });

        // (c) Periodic refresh tick while streaming is active.
        long periodMs = Math.max(1000L / Math.max(1, maxFps), 120L);
        periodicTask = fallbackExec.scheduleAtFixedRate(() -> {
            if (!streaming.get()) {
                return;
            }
            long elapsed = System.currentTimeMillis() - lastPushMs.get();
            if (elapsed >= periodMs) {
                captureUiAutomationFrame(false);
            }
        }, periodMs, periodMs, TimeUnit.MILLISECONDS);
    }

    private void captureUiAutomationFrame(boolean force) {
        if (!streaming.get()) {
            return;
        }
        long now = System.currentTimeMillis();
        long prev = lastPushMs.get();
        if (!force && prev > 0 && (now - prev) < minIntervalMs) {
            return;
        }

        Bitmap bmp = null;
        try {
            bmp = uiAutomation.takeScreenshot();
            if (bmp == null || !streaming.get()) {
                return;
            }
            int w = bmp.getWidth();
            int h = bmp.getHeight();
            int tw = targetW;
            int th = targetH;
            if (tw > 0 && th > 0 && (w != tw || h != th)) {
                int[] scaled = computeScaledSize(w, h, Math.max(tw, th));
                Bitmap scaledBmp = Bitmap.createScaledBitmap(bmp, scaled[0], scaled[1], true);
                if (scaledBmp != bmp) {
                    bmp.recycle();
                    bmp = scaledBmp;
                }
                w = bmp.getWidth();
                h = bmp.getHeight();
            }

            long ts = System.currentTimeMillis();
            byte[] payload;
            synchronized (encodeLock) {
                payload = encodeFramePayloadLocked(bmp, w, h, ts);
            }
            if (payload != null && streaming.get()) {
                lastPushMs.set(ts);
                sink.onFramePayload(payload);
            }
        } catch (Throwable t) {
            System.err.println("FrameStreamer UiAutomation frame error: " + t.getMessage());
        } finally {
            if (bmp != null && !bmp.isRecycled()) {
                bmp.recycle();
            }
        }
    }

    private byte[] encodeFramePayloadLocked(Bitmap bmp, int width, int height, long tsMs) {
        jpegOut.reset();
        if (!bmp.compress(Bitmap.CompressFormat.JPEG, jpegQuality, jpegOut)) {
            return null;
        }
        int seq = frameSeq.incrementAndGet();
        byte[] jpegBytes = jpegOut.toByteArray();
        byte[] payload = new byte[16 + jpegBytes.length];
        ByteBuffer bb = ByteBuffer.wrap(payload).order(ByteOrder.BIG_ENDIAN);
        bb.putInt(seq);
        bb.putLong(tsMs);
        bb.putShort((short) (width & 0xFFFF));
        bb.putShort((short) (height & 0xFFFF));
        System.arraycopy(jpegBytes, 0, payload, 16, jpegBytes.length);
        return payload;
    }

    private DisplayMetricsInfo probeDisplaySize() {
        // Try DisplayManagerGlobal.getInstance().getDisplayInfo(0)
        try {
            Class<?> dmgClass = Class.forName("android.hardware.display.DisplayManagerGlobal");
            Object dmg = dmgClass.getMethod("getInstance").invoke(null);
            if (dmg != null) {
                Object info = dmgClass.getMethod("getDisplayInfo", int.class).invoke(dmg, 0);
                if (info != null) {
                    Field wf = info.getClass().getField("logicalWidth");
                    Field hf = info.getClass().getField("logicalHeight");
                    int w = wf.getInt(info);
                    int h = hf.getInt(info);
                    int dpi = 420;
                    try {
                        dpi = info.getClass().getField("logicalDensityDpi").getInt(info);
                    } catch (Throwable ignored) {
                    }
                    if (w > 0 && h > 0) {
                        return new DisplayMetricsInfo(w, h, dpi > 0 ? dpi : 420);
                    }
                }
            }
        } catch (Throwable ignored) {
        }

        // Fallback: probe via takeScreenshot()
        Bitmap bmp = null;
        try {
            bmp = uiAutomation.takeScreenshot();
            if (bmp != null && bmp.getWidth() > 0 && bmp.getHeight() > 0) {
                return new DisplayMetricsInfo(bmp.getWidth(), bmp.getHeight(), 420);
            }
        } catch (Throwable ignored) {
        } finally {
            if (bmp != null && !bmp.isRecycled()) {
                bmp.recycle();
            }
        }

        return new DisplayMetricsInfo(1080, 2400, 420);
    }

    private static int[] computeScaledSize(int w, int h, int maxDim) {
        if (maxDim <= 0 || (w <= maxDim && h <= maxDim)) {
            return new int[]{Math.max(2, w & ~1), Math.max(2, h & ~1)};
        }
        int newW;
        int newH;
        if (w >= h) {
            newW = maxDim;
            newH = Math.max(2, (int) Math.round((double) h * maxDim / (double) w));
        } else {
            newH = maxDim;
            newW = Math.max(2, (int) Math.round((double) w * maxDim / (double) h));
        }
        // Keep even dimensions for hardware ImageReader compatibility.
        newW = Math.max(2, (newW + 1) & ~1);
        newH = Math.max(2, (newH + 1) & ~1);
        return new int[]{newW, newH};
    }

    private static final class DisplayMetricsInfo {
        final int width;
        final int height;
        final int densityDpi;

        DisplayMetricsInfo(int width, int height, int densityDpi) {
            this.width = width;
            this.height = height;
            this.densityDpi = densityDpi;
        }
    }
}
