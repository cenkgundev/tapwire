package dev.tapwire;

import android.accessibilityservice.AccessibilityServiceInfo;
import android.app.UiAutomation;
import android.graphics.Bitmap;
import android.graphics.Rect;
import android.os.Bundle;
import android.os.HandlerThread;
import android.os.Looper;
import android.os.SystemClock;
import android.view.InputDevice;
import android.view.KeyCharacterMap;
import android.view.KeyEvent;
import android.view.MotionEvent;
import android.view.accessibility.AccessibilityEvent;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.accessibility.AccessibilityWindowInfo;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.BufferedInputStream;
import java.io.BufferedOutputStream;
import java.io.ByteArrayOutputStream;
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.EOFException;
import java.io.IOException;
import java.lang.reflect.Constructor;
import java.lang.reflect.Method;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

public final class Daemon {

    private static final int DEFAULT_PORT = 29180;
    private static final int MAX_FRAME_LEN = 64 * 1024 * 1024;
    private static final long DEBOUNCE_MS = 16L;
    private static final long MAX_DEBOUNCE_DELAY_MS = 64L;

    // Request message types
    private static final byte MSG_PING = 0x01;
    private static final byte MSG_DUMP = 0x02;
    private static final byte MSG_TAP = 0x03;
    private static final byte MSG_SWIPE = 0x04;
    private static final byte MSG_KEY = 0x05;
    private static final byte MSG_TEXT = 0x06;
    private static final byte MSG_WAIT_FOR = 0x07;
    private static final byte MSG_SCREENSHOT = 0x08;
    private static final byte MSG_MACRO = 0x09;
    private static final byte MSG_STREAM_START = 0x0A;
    private static final byte MSG_STREAM_STOP = 0x0B;

    // Response / push message types
    private static final byte MSG_OK = (byte) 0x80;
    private static final byte MSG_PONG = (byte) 0x81;
    private static final byte MSG_TREE_RESP = (byte) 0x82;
    private static final byte MSG_IMG_RESP = (byte) 0x83;
    private static final byte MSG_MACRO_RESP = (byte) 0x84;
    private static final byte MSG_TREE_PUSH = (byte) 0x90;
    private static final byte MSG_FRAME_PUSH = (byte) 0x91;
    private static final byte MSG_ERR = (byte) 0xFF;

    private static final int FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES = 1;

    private final int port;
    private final AtomicBoolean running = new AtomicBoolean(true);
    private final AtomicLong seqGen = new AtomicLong(0);
    private final Object waitLock = new Object();
    private final Object debounceLock = new Object();
    private final AtomicReference<ClientConn> activeClient = new AtomicReference<>(null);

    private HandlerThread handlerThread;
    private UiAutomation uiAutomation;
    private ServerSocket serverSocket;
    private ScheduledExecutorService debounceExec;
    private ExecutorService workerExec;
    private ScheduledFuture<?> pendingDebounce;
    private long firstPendingEventMs;
    private volatile Snapshot latestSnapshot;
    private FrameStreamer frameStreamer;

    private Daemon(int port) {
        this.port = port;
    }

    public static void main(String[] args) {
        int port = DEFAULT_PORT;
        if (args != null && args.length > 0) {
            try {
                port = Integer.parseInt(args[0]);
            } catch (NumberFormatException ignored) {
                System.err.println("Invalid port arg, using default " + DEFAULT_PORT);
            }
        }
        Daemon daemon = new Daemon(port);
        try {
            daemon.start();
        } catch (Throwable t) {
            System.err.println("TapWire daemon fatal error: " + t);
            t.printStackTrace(System.err);
            System.exit(1);
        }
    }

    private void start() throws Exception {
        initUiAutomation();

        debounceExec = Executors.newSingleThreadScheduledExecutor(r -> {
            Thread t = new Thread(r, "tapwire-debounce");
            t.setDaemon(true);
            return t;
        });

        workerExec = Executors.newCachedThreadPool(r -> {
            Thread t = new Thread(r, "tapwire-worker");
            t.setDaemon(true);
            return t;
        });

        Runtime.getRuntime().addShutdownHook(new Thread(this::shutdown, "tapwire-shutdown"));

        frameStreamer = new FrameStreamer(uiAutomation, this::pushFrameToClient);

        uiAutomation.setOnAccessibilityEventListener(event -> {
            if (event == null) {
                return;
            }
            int type = event.getEventType();
            if (type == AccessibilityEvent.TYPE_WINDOW_STATE_CHANGED
                    || type == AccessibilityEvent.TYPE_WINDOW_CONTENT_CHANGED
                    || type == AccessibilityEvent.TYPE_VIEW_SCROLLED) {
                scheduleSnapshotPush();
                if (frameStreamer != null) {
                    frameStreamer.notifyAccessibilityEvent();
                }
            }
        });

        // Build an initial snapshot so the cache is warm immediately.
        updateSnapshot(false);

        serverSocket = new ServerSocket(port, 8, InetAddress.getByName("127.0.0.1"));
        serverSocket.setReuseAddress(true);
        System.out.println("TapWire daemon listening on 127.0.0.1:" + port);
        System.out.flush();

        while (running.get()) {
            Socket socket;
            try {
                socket = serverSocket.accept();
            } catch (IOException e) {
                if (!running.get()) {
                    break;
                }
                System.err.println("Accept error: " + e.getMessage());
                continue;
            }
            final Socket clientSocket = socket;
            Thread clientThread = new Thread(() -> handleClient(clientSocket), "tapwire-client");
            clientThread.setDaemon(true);
            clientThread.start();
        }
    }

    private void initUiAutomation() throws Exception {
        handlerThread = new HandlerThread("tapwire-uiauto");
        handlerThread.start();
        Looper looper = handlerThread.getLooper();

        Class<?> connClass = Class.forName("android.app.UiAutomationConnection");
        Constructor<?> connCtor = connClass.getDeclaredConstructor();
        connCtor.setAccessible(true);
        Object conn = connCtor.newInstance();

        Class<?> iConnClass = Class.forName("android.app.IUiAutomationConnection");
        Constructor<UiAutomation> uiCtor = UiAutomation.class.getDeclaredConstructor(Looper.class, iConnClass);
        uiCtor.setAccessible(true);
        uiAutomation = uiCtor.newInstance(looper, conn);

        try {
            Method connectWithFlags = UiAutomation.class.getMethod("connect", int.class);
            connectWithFlags.invoke(uiAutomation, FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES);
        } catch (NoSuchMethodException e) {
            Method connectNoArgs = UiAutomation.class.getMethod("connect");
            connectNoArgs.invoke(uiAutomation);
        }

        // Request view IDs and interactive windows without failing on stricter ROMs.
        try {
            AccessibilityServiceInfo info = uiAutomation.getServiceInfo();
            if (info != null) {
                info.flags |= AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS
                        | AccessibilityServiceInfo.FLAG_INCLUDE_NOT_IMPORTANT_VIEWS
                        | AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS;
                info.eventTypes = AccessibilityEvent.TYPES_ALL_MASK;
                uiAutomation.setServiceInfo(info);
            }
        } catch (Throwable ignored) {
        }
    }

    private void shutdown() {
        if (!running.compareAndSet(true, false)) {
            return;
        }
        if (frameStreamer != null) {
            frameStreamer.stop();
        }
        ClientConn client = activeClient.getAndSet(null);
        if (client != null) {
            client.closeQuietly();
        }
        if (serverSocket != null) {
            try {
                serverSocket.close();
            } catch (IOException ignored) {
            }
        }
        if (debounceExec != null) {
            debounceExec.shutdownNow();
        }
        if (workerExec != null) {
            workerExec.shutdownNow();
        }
        if (uiAutomation != null) {
            try {
                Method disconnect = UiAutomation.class.getMethod("disconnect");
                disconnect.invoke(uiAutomation);
            } catch (Throwable ignored) {
            }
        }
        if (handlerThread != null) {
            try {
                handlerThread.quitSafely();
            } catch (Throwable ignored) {
            }
        }
    }

    private void scheduleSnapshotPush() {
        synchronized (debounceLock) {
            if (!running.get()) {
                return;
            }
            long now = SystemClock.uptimeMillis();
            if (pendingDebounce != null && !pendingDebounce.isDone()) {
                if (now - firstPendingEventMs >= MAX_DEBOUNCE_DELAY_MS) {
                    // Already waited too long under continuous events; let the pending push fire.
                    return;
                }
                pendingDebounce.cancel(false);
            } else {
                firstPendingEventMs = now;
            }
            long remainingMax = Math.max(0L, MAX_DEBOUNCE_DELAY_MS - (now - firstPendingEventMs));
            long delay = Math.min(DEBOUNCE_MS, remainingMax);
            pendingDebounce = debounceExec.schedule(() -> {
                synchronized (debounceLock) {
                    firstPendingEventMs = 0L;
                }
                try {
                    updateSnapshot(true);
                } catch (Throwable t) {
                    System.err.println("Snapshot push error: " + t.getMessage());
                }
            }, delay, TimeUnit.MILLISECONDS);
        }
    }

    private Snapshot updateSnapshot(boolean pushToClient) {
        Snapshot snap = buildSnapshot();
        synchronized (waitLock) {
            latestSnapshot = snap;
            waitLock.notifyAll();
        }
        if (pushToClient) {
            ClientConn client = activeClient.get();
            if (client != null) {
                try {
                    client.writeFrame(MSG_TREE_PUSH, 0, snap.jsonBytes);
                } catch (IOException ignored) {
                    client.closeQuietly();
                }
            }
        }
        return snap;
    }

    private void pushFrameToClient(byte[] framePayload) {
        ClientConn client = activeClient.get();
        if (client == null || client.isClosed()) {
            return;
        }
        try {
            client.writeFrame(MSG_FRAME_PUSH, 0, framePayload);
        } catch (IOException ignored) {
            client.closeQuietly();
        }
    }

    private void handleClient(Socket socket) {
        try {
            socket.setTcpNoDelay(true);
        } catch (IOException ignored) {
        }

        ClientConn conn;
        try {
            conn = new ClientConn(socket);
        } catch (IOException e) {
            try {
                socket.close();
            } catch (IOException ignored) {
            }
            return;
        }

        ClientConn prev = activeClient.getAndSet(conn);
        if (prev != null) {
            prev.closeQuietly();
        }

        // Send an immediate initial snapshot push on connect.
        try {
            Snapshot initial = updateSnapshot(false);
            conn.writeFrame(MSG_TREE_PUSH, 0, initial.jsonBytes);
        } catch (IOException e) {
            conn.closeQuietly();
            activeClient.compareAndSet(conn, null);
            return;
        }

        try {
            while (running.get() && !conn.isClosed()) {
                int totalLen;
                try {
                    totalLen = conn.in.readInt();
                } catch (EOFException eof) {
                    break;
                }
                if (totalLen < 5 || totalLen > MAX_FRAME_LEN) {
                    throw new IOException("Invalid frame length: " + totalLen);
                }
                byte msgType = conn.in.readByte();
                int reqId = conn.in.readInt();
                int payloadLen = totalLen - 5;
                byte[] payload = new byte[payloadLen];
                if (payloadLen > 0) {
                    conn.in.readFully(payload);
                }

                // Dispatch blocking/long ops (WAIT_FOR, MACRO, STREAM_START) on worker pool so PING/pushes stay responsive.
                if (msgType == MSG_WAIT_FOR || msgType == MSG_MACRO || msgType == MSG_STREAM_START) {
                    final byte fType = msgType;
                    final int fReqId = reqId;
                    final byte[] fPayload = payload;
                    workerExec.execute(() -> dispatchAndReply(conn, fType, fReqId, fPayload));
                } else {
                    dispatchAndReply(conn, msgType, reqId, payload);
                }
            }
        } catch (IOException ignored) {
            // Client disconnected; clean up and accept next connection.
        } finally {
            conn.closeQuietly();
            if (activeClient.compareAndSet(conn, null)) {
                if (frameStreamer != null) {
                    frameStreamer.stop();
                }
            }
        }
    }

    private void dispatchAndReply(ClientConn conn, byte msgType, int reqId, byte[] payload) {
        try {
            switch (msgType) {
                case MSG_PING:
                    conn.writeFrame(MSG_PONG, reqId, new byte[0]);
                    break;

                case MSG_DUMP: {
                    Snapshot snap = updateSnapshot(false);
                    conn.writeFrame(MSG_TREE_RESP, reqId, snap.jsonBytes);
                    break;
                }

                case MSG_TAP: {
                    if (payload.length < 8) {
                        throw new IllegalArgumentException("TAP requires 8 bytes (x, y)");
                    }
                    ByteBuffer bb = ByteBuffer.wrap(payload).order(ByteOrder.BIG_ENDIAN);
                    int x = bb.getInt();
                    int y = bb.getInt();
                    injectTap(x, y);
                    conn.writeFrame(MSG_OK, reqId, new byte[0]);
                    break;
                }

                case MSG_SWIPE: {
                    if (payload.length < 20) {
                        throw new IllegalArgumentException("SWIPE requires 20 bytes (x1, y1, x2, y2, ms)");
                    }
                    ByteBuffer bb = ByteBuffer.wrap(payload).order(ByteOrder.BIG_ENDIAN);
                    int x1 = bb.getInt();
                    int y1 = bb.getInt();
                    int x2 = bb.getInt();
                    int y2 = bb.getInt();
                    int durationMs = bb.getInt();
                    injectSwipe(x1, y1, x2, y2, durationMs);
                    conn.writeFrame(MSG_OK, reqId, new byte[0]);
                    break;
                }

                case MSG_KEY: {
                    if (payload.length < 4) {
                        throw new IllegalArgumentException("KEY requires 4 bytes (keycode)");
                    }
                    ByteBuffer bb = ByteBuffer.wrap(payload).order(ByteOrder.BIG_ENDIAN);
                    int keycode = bb.getInt();
                    injectKey(keycode);
                    conn.writeFrame(MSG_OK, reqId, new byte[0]);
                    break;
                }

                case MSG_TEXT: {
                    String text = new String(payload, StandardCharsets.UTF_8);
                    setTextOnFocusedOrEditable(text);
                    conn.writeFrame(MSG_OK, reqId, new byte[0]);
                    break;
                }

                case MSG_WAIT_FOR: {
                    if (payload.length < 4) {
                        throw new IllegalArgumentException("WAIT_FOR requires at least 4 bytes (timeoutMs)");
                    }
                    ByteBuffer bb = ByteBuffer.wrap(payload).order(ByteOrder.BIG_ENDIAN);
                    int timeoutMs = bb.getInt();
                    String query = new String(payload, 4, payload.length - 4, StandardCharsets.UTF_8);
                    Snapshot matched = waitForQuery(query, timeoutMs);
                    if (matched != null) {
                        conn.writeFrame(MSG_TREE_RESP, reqId, matched.jsonBytes);
                    } else {
                        conn.writeFrame(MSG_ERR, reqId, ("timeout waiting for: " + query).getBytes(StandardCharsets.UTF_8));
                    }
                    break;
                }

                case MSG_SCREENSHOT: {
                    int maxDim = 0;
                    int quality = 80;
                    if (payload.length >= 8) {
                        ByteBuffer bb = ByteBuffer.wrap(payload).order(ByteOrder.BIG_ENDIAN);
                        maxDim = bb.getInt();
                        quality = bb.getInt();
                    }
                    byte[] jpeg = captureScreenshot(maxDim, quality);
                    conn.writeFrame(MSG_IMG_RESP, reqId, jpeg);
                    break;
                }

                case MSG_MACRO: {
                    String macroJson = new String(payload, StandardCharsets.UTF_8);
                    String respJson = runMacro(macroJson);
                    conn.writeFrame(MSG_MACRO_RESP, reqId, respJson.getBytes(StandardCharsets.UTF_8));
                    break;
                }

                case MSG_STREAM_START: {
                    int maxDim = 768;
                    int quality = 75;
                    int maxFps = 15;
                    if (payload.length >= 12) {
                        ByteBuffer bb = ByteBuffer.wrap(payload).order(ByteOrder.BIG_ENDIAN);
                        maxDim = bb.getInt();
                        quality = bb.getInt();
                        maxFps = bb.getInt();
                    }
                    FrameStreamer.StartInfo info = frameStreamer.start(maxDim, quality, maxFps);
                    conn.writeFrame(MSG_OK, reqId, info.toJson().getBytes(StandardCharsets.UTF_8));
                    break;
                }

                case MSG_STREAM_STOP: {
                    if (frameStreamer != null) {
                        frameStreamer.stop();
                    }
                    conn.writeFrame(MSG_OK, reqId, new byte[0]);
                    break;
                }

                default:
                    conn.writeFrame(MSG_ERR, reqId, ("unknown msgType: 0x" + Integer.toHexString(msgType & 0xFF)).getBytes(StandardCharsets.UTF_8));
                    break;
            }
        } catch (Throwable t) {
            String msg = t.getMessage();
            if (msg == null || msg.isEmpty()) {
                msg = t.getClass().getSimpleName();
            }
            try {
                conn.writeFrame(MSG_ERR, reqId, msg.getBytes(StandardCharsets.UTF_8));
            } catch (IOException ignored) {
                conn.closeQuietly();
            }
        }
    }

    private void injectTap(int x, int y) {
        long downTime = SystemClock.uptimeMillis();
        MotionEvent down = MotionEvent.obtain(downTime, downTime, MotionEvent.ACTION_DOWN, x, y, 0);
        down.setSource(InputDevice.SOURCE_TOUCHSCREEN);
        MotionEvent up = null;
        try {
            if (!uiAutomation.injectInputEvent(down, true)) {
                // Fallback for permissioncontroller / protected overlays where UiAutomation injection is rejected.
                if (fallbackShellInputTap(x, y)) {
                    return;
                }
                throw new RuntimeException("injectInputEvent ACTION_DOWN failed");
            }
            long upTime = SystemClock.uptimeMillis();
            if (upTime <= downTime) {
                upTime = downTime + 10;
            }
            up = MotionEvent.obtain(downTime, upTime, MotionEvent.ACTION_UP, x, y, 0);
            up.setSource(InputDevice.SOURCE_TOUCHSCREEN);
            if (!uiAutomation.injectInputEvent(up, true)) {
                throw new RuntimeException("injectInputEvent ACTION_UP failed");
            }
        } finally {
            down.recycle();
            if (up != null) {
                up.recycle();
            }
        }
    }

    private boolean fallbackShellInputTap(int x, int y) {
        try {
            Process p = Runtime.getRuntime().exec(new String[]{
                    "input", "tap", String.valueOf(x), String.valueOf(y)
            });
            boolean finished = p.waitFor(2, TimeUnit.SECONDS);
            if (!finished) {
                p.destroyForcibly();
                return false;
            }
            return p.exitValue() == 0;
        } catch (Throwable ignored) {
            return false;
        }
    }

    private void injectSwipe(int x1, int y1, int x2, int y2, int durationMs) {
        if (durationMs < 10) {
            durationMs = 200;
        }
        int steps = Math.max(2, durationMs / 10);
        long stepDelay = Math.max(1L, durationMs / steps);

        long downTime = SystemClock.uptimeMillis();
        MotionEvent down = MotionEvent.obtain(downTime, downTime, MotionEvent.ACTION_DOWN, x1, y1, 0);
        down.setSource(InputDevice.SOURCE_TOUCHSCREEN);
        try {
            if (!uiAutomation.injectInputEvent(down, true)) {
                throw new RuntimeException("injectInputEvent swipe ACTION_DOWN failed");
            }
        } finally {
            down.recycle();
        }

        boolean gestureFinished = false;
        float lastX = x1;
        float lastY = y1;
        try {
            for (int i = 1; i < steps; i++) {
                SystemClock.sleep(stepDelay);
                float t = (float) i / (float) steps;
                float cx = x1 + (x2 - x1) * t;
                float cy = y1 + (y2 - y1) * t;
                lastX = cx;
                lastY = cy;
                long eventTime = SystemClock.uptimeMillis();
                MotionEvent move = MotionEvent.obtain(downTime, eventTime, MotionEvent.ACTION_MOVE, cx, cy, 0);
                move.setSource(InputDevice.SOURCE_TOUCHSCREEN);
                try {
                    if (!uiAutomation.injectInputEvent(move, true)) {
                        throw new RuntimeException("injectInputEvent swipe ACTION_MOVE failed");
                    }
                } finally {
                    move.recycle();
                }
            }

            SystemClock.sleep(stepDelay);
            long upTime = SystemClock.uptimeMillis();
            MotionEvent up = MotionEvent.obtain(downTime, upTime, MotionEvent.ACTION_UP, x2, y2, 0);
            up.setSource(InputDevice.SOURCE_TOUCHSCREEN);
            try {
                if (!uiAutomation.injectInputEvent(up, true)) {
                    throw new RuntimeException("injectInputEvent swipe ACTION_UP failed");
                }
                gestureFinished = true;
            } finally {
                up.recycle();
            }
        } finally {
            if (!gestureFinished) {
                long cancelTime = Math.max(downTime, SystemClock.uptimeMillis());
                MotionEvent cancel = MotionEvent.obtain(downTime, cancelTime, MotionEvent.ACTION_CANCEL, lastX, lastY, 0);
                cancel.setSource(InputDevice.SOURCE_TOUCHSCREEN);
                try {
                    uiAutomation.injectInputEvent(cancel, true);
                } catch (Throwable ignored) {
                } finally {
                    cancel.recycle();
                }
            }
        }
    }

    private void injectKey(int keycode) {
        long now = SystemClock.uptimeMillis();
        KeyEvent down = new KeyEvent(now, now, KeyEvent.ACTION_DOWN, keycode, 0, 0,
                KeyCharacterMap.VIRTUAL_KEYBOARD, 0, 0, InputDevice.SOURCE_KEYBOARD);
        KeyEvent up = new KeyEvent(now, now + 10, KeyEvent.ACTION_UP, keycode, 0, 0,
                KeyCharacterMap.VIRTUAL_KEYBOARD, 0, 0, InputDevice.SOURCE_KEYBOARD);
        if (!uiAutomation.injectInputEvent(down, true)) {
            throw new RuntimeException("injectInputEvent KeyEvent DOWN failed for code " + keycode);
        }
        if (!uiAutomation.injectInputEvent(up, true)) {
            throw new RuntimeException("injectInputEvent KeyEvent UP failed for code " + keycode);
        }
    }

    private void setTextOnFocusedOrEditable(String text) {
        AccessibilityNodeInfo root = uiAutomation.getRootInActiveWindow();
        if (root == null) {
            throw new RuntimeException("no active window root");
        }
        AccessibilityNodeInfo target = null;
        try {
            target = root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT);
            if (target == null) {
                target = findFirstFocusedEditable(root);
            }
            if (target == null) {
                target = findFirstEditable(root);
            }
            if (target == null) {
                throw new RuntimeException("no focused or editable node found");
            }
            Bundle args = new Bundle();
            args.putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, text);
            boolean ok = target.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args);
            if (!ok) {
                throw new RuntimeException("ACTION_SET_TEXT returned false");
            }
        } finally {
            if (target != null && target != root) {
                try {
                    target.recycle();
                } catch (Throwable ignored) {
                }
            }
            try {
                root.recycle();
            } catch (Throwable ignored) {
            }
        }
    }

    private AccessibilityNodeInfo findFirstFocusedEditable(AccessibilityNodeInfo node) {
        if (node == null) {
            return null;
        }
        if (node.isFocused() && node.isEditable()) {
            return node;
        }
        int count = node.getChildCount();
        for (int i = 0; i < count; i++) {
            AccessibilityNodeInfo child = node.getChild(i);
            if (child == null) {
                continue;
            }
            AccessibilityNodeInfo found = findFirstFocusedEditable(child);
            if (found != null) {
                if (found != child) {
                    try {
                        child.recycle();
                    } catch (Throwable ignored) {
                    }
                }
                return found;
            }
            try {
                child.recycle();
            } catch (Throwable ignored) {
            }
        }
        return null;
    }

    private AccessibilityNodeInfo findFirstEditable(AccessibilityNodeInfo node) {
        if (node == null) {
            return null;
        }
        if (node.isEditable()) {
            return node;
        }
        int count = node.getChildCount();
        for (int i = 0; i < count; i++) {
            AccessibilityNodeInfo child = node.getChild(i);
            if (child == null) {
                continue;
            }
            AccessibilityNodeInfo found = findFirstEditable(child);
            if (found != null) {
                if (found != child) {
                    try {
                        child.recycle();
                    } catch (Throwable ignored) {
                    }
                }
                return found;
            }
            try {
                child.recycle();
            } catch (Throwable ignored) {
            }
        }
        return null;
    }

    private Snapshot waitForQuery(String query, int timeoutMs) throws InterruptedException {
        if (timeoutMs <= 0) {
            timeoutMs = 5000;
        }
        long deadline = System.currentTimeMillis() + timeoutMs;

        Snapshot current = latestSnapshot;
        if (current == null) {
            current = updateSnapshot(false);
        }
        if (findNode(current, query) != null) {
            return current;
        }

        long seenSeq = current.seq;
        synchronized (waitLock) {
            while (running.get()) {
                Snapshot snap = latestSnapshot;
                if (snap != null && snap.seq != seenSeq) {
                    seenSeq = snap.seq;
                    if (findNode(snap, query) != null) {
                        return snap;
                    }
                }
                long remaining = deadline - System.currentTimeMillis();
                if (remaining <= 0) {
                    return null;
                }
                waitLock.wait(remaining);
            }
        }
        return null;
    }

    private byte[] captureScreenshot(int maxDim, int quality) {
        if (quality <= 0 || quality > 100) {
            quality = 80;
        }
        Bitmap bmp = uiAutomation.takeScreenshot();
        if (bmp == null) {
            throw new RuntimeException("takeScreenshot returned null");
        }
        try {
            int w = bmp.getWidth();
            int h = bmp.getHeight();
            if (maxDim > 0 && (w > maxDim || h > maxDim)) {
                int newW;
                int newH;
                if (w >= h) {
                    newW = maxDim;
                    newH = Math.max(1, (int) Math.round((double) h * maxDim / (double) w));
                } else {
                    newH = maxDim;
                    newW = Math.max(1, (int) Math.round((double) w * maxDim / (double) h));
                }
                Bitmap scaled = Bitmap.createScaledBitmap(bmp, newW, newH, true);
                if (scaled != bmp) {
                    bmp.recycle();
                    bmp = scaled;
                }
            }
            ByteArrayOutputStream out = new ByteArrayOutputStream(32768);
            if (!bmp.compress(Bitmap.CompressFormat.JPEG, quality, out)) {
                throw new RuntimeException("Bitmap JPEG compress failed");
            }
            return out.toByteArray();
        } finally {
            if (!bmp.isRecycled()) {
                bmp.recycle();
            }
        }
    }

    private String runMacro(String macroJson) throws Exception {
        JSONArray steps = new JSONArray(macroJson);
        JSONArray results = new JSONArray();
        JSONObject out = new JSONObject();

        for (int i = 0; i < steps.length(); i++) {
            JSONObject step = steps.getJSONObject(i);
            String op = step.optString("op", "");
            JSONObject stepRes = new JSONObject();
            stepRes.put("index", i);
            stepRes.put("op", op);

            try {
                switch (op) {
                    case "tap_text": {
                        String q = step.getString("q");
                        Snapshot snap = latestSnapshot;
                        NodeEntry node = snap != null ? findNode(snap, q) : null;
                        if (node == null) {
                            snap = updateSnapshot(false);
                            node = findNode(snap, q);
                        }
                        if (node == null) {
                            throw new RuntimeException("node not found: " + q);
                        }
                        injectTap(node.cx, node.cy);
                        stepRes.put("ok", true);
                        stepRes.put("x", node.cx);
                        stepRes.put("y", node.cy);
                        break;
                    }
                    case "tap_xy": {
                        int x = step.getInt("x");
                        int y = step.getInt("y");
                        injectTap(x, y);
                        stepRes.put("ok", true);
                        stepRes.put("x", x);
                        stepRes.put("y", y);
                        break;
                    }
                    case "wait_text": {
                        String q = step.getString("q");
                        int timeout = step.optInt("timeout", 3000);
                        Snapshot matched = waitForQuery(q, timeout);
                        if (matched == null) {
                            throw new RuntimeException("timeout waiting for: " + q);
                        }
                        stepRes.put("ok", true);
                        stepRes.put("seq", matched.seq);
                        break;
                    }
                    case "swipe": {
                        int x1 = step.getInt("x1");
                        int y1 = step.getInt("y1");
                        int x2 = step.getInt("x2");
                        int y2 = step.getInt("y2");
                        int ms = step.optInt("ms", 200);
                        injectSwipe(x1, y1, x2, y2, ms);
                        stepRes.put("ok", true);
                        break;
                    }
                    case "key": {
                        int code = step.getInt("code");
                        injectKey(code);
                        stepRes.put("ok", true);
                        break;
                    }
                    case "text": {
                        String text = step.getString("text");
                        setTextOnFocusedOrEditable(text);
                        stepRes.put("ok", true);
                        break;
                    }
                    case "dump": {
                        Snapshot snap = updateSnapshot(false);
                        stepRes.put("ok", true);
                        stepRes.put("tree", new JSONObject(snap.json));
                        break;
                    }
                    case "sleep": {
                        int ms = step.optInt("ms", 100);
                        if (ms > 0) {
                            SystemClock.sleep(ms);
                        }
                        stepRes.put("ok", true);
                        break;
                    }
                    case "tap_wait": {
                        String q = step.getString("q");
                        String waitQuery = step.getString("wait");
                        int timeout = step.optInt("timeout", 3000);
                        Snapshot snap = latestSnapshot;
                        NodeEntry node = snap != null ? findNode(snap, q) : null;
                        if (node == null) {
                            snap = updateSnapshot(false);
                            node = findNode(snap, q);
                        }
                        if (node == null) {
                            throw new RuntimeException("node not found: " + q);
                        }
                        injectTap(node.cx, node.cy);
                        Snapshot matched = waitForQuery(waitQuery, timeout);
                        if (matched == null) {
                            throw new RuntimeException("timeout waiting for: " + waitQuery);
                        }
                        stepRes.put("ok", true);
                        stepRes.put("x", node.cx);
                        stepRes.put("y", node.cy);
                        stepRes.put("seq", matched.seq);
                        stepRes.put("tree", new JSONObject(matched.json));
                        break;
                    }
                    case "scroll_collect": {
                        int swipes = step.optInt("swipes", 5);
                        int x1 = step.optInt("x1", 540);
                        int y1 = step.optInt("y1", 1800);
                        int x2 = step.optInt("x2", 540);
                        int y2 = step.optInt("y2", 600);
                        int ms = step.optInt("ms", 250);
                        int settleMs = step.optInt("settle_ms", 250);
                        String filter = step.optString("filter", "").trim().toLowerCase(Locale.ROOT);

                        LinkedHashSet<String> collected = new LinkedHashSet<>();
                        int totalPasses = Math.max(0, swipes);
                        for (int s = 0; s <= totalPasses; s++) {
                            Snapshot snap = updateSnapshot(false);
                            for (NodeEntry n : snap.nodes) {
                                if (!n.visible) {
                                    continue;
                                }
                                String t = n.text != null ? n.text.trim() : "";
                                if (!t.isEmpty() && (filter.isEmpty() || t.toLowerCase(Locale.ROOT).contains(filter))) {
                                    collected.add(t);
                                }
                                String d = n.desc != null ? n.desc.trim() : "";
                                if (!d.isEmpty() && (filter.isEmpty() || d.toLowerCase(Locale.ROOT).contains(filter))) {
                                    collected.add(d);
                                }
                            }
                            if (s < totalPasses) {
                                injectSwipe(x1, y1, x2, y2, ms);
                                if (settleMs > 0) {
                                    SystemClock.sleep(settleMs);
                                }
                            }
                        }

                        JSONArray items = new JSONArray();
                        for (String item : collected) {
                            items.put(item);
                        }
                        stepRes.put("ok", true);
                        stepRes.put("count", collected.size());
                        stepRes.put("items", items);
                        break;
                    }
                    default:
                        throw new IllegalArgumentException("unknown macro op: " + op);
                }
            } catch (Throwable t) {
                stepRes.put("ok", false);
                stepRes.put("error", t.getMessage() != null ? t.getMessage() : t.getClass().getSimpleName());
                results.put(stepRes);
                out.put("ok", false);
                out.put("failedStep", i);
                out.put("error", stepRes.getString("error"));
                out.put("steps", results);
                return out.toString();
            }
            results.put(stepRes);
        }

        out.put("ok", true);
        out.put("steps", results);
        return out.toString();
    }

    private Snapshot buildSnapshot() {
        long seq = seqGen.incrementAndGet();
        long ts = System.currentTimeMillis();
        String pkg = "";
        List<NodeEntry> nodes = new ArrayList<>(64);

        AccessibilityNodeInfo root = null;
        try {
            root = uiAutomation.getRootInActiveWindow();
        } catch (Throwable ignored) {
        }

        if (root != null) {
            try {
                CharSequence pkgCs = root.getPackageName();
                if (pkgCs != null) {
                    pkg = pkgCs.toString();
                }
                collectNodes(root, nodes, new Rect());
            } finally {
                try {
                    root.recycle();
                } catch (Throwable ignored) {
                }
            }
        }

        // Fallback for apps/screens where getRootInActiveWindow() returns null or empty.
        if (nodes.isEmpty()) {
            List<AccessibilityWindowInfo> windows = null;
            try {
                windows = uiAutomation.getWindows();
            } catch (Throwable ignored) {
            }
            if (windows != null && !windows.isEmpty()) {
                try {
                    AccessibilityWindowInfo bestWin = null;
                    int bestScore = -1;
                    for (AccessibilityWindowInfo win : windows) {
                        if (win == null) {
                            continue;
                        }
                        int winType = win.getType();
                        if (winType != AccessibilityWindowInfo.TYPE_APPLICATION
                                && winType != AccessibilityWindowInfo.TYPE_SYSTEM) {
                            continue;
                        }
                        int score = (win.isFocused() ? 100 : 0)
                                + (win.isActive() ? 50 : 0)
                                + (winType == AccessibilityWindowInfo.TYPE_APPLICATION ? 20 : 0);
                        if (score > bestScore) {
                            bestScore = score;
                            bestWin = win;
                        }
                    }
                    // Try best window first, then any remaining app/system window with a root.
                    if (bestWin != null) {
                        pkg = collectFromWindow(bestWin, nodes, pkg);
                    }
                    if (nodes.isEmpty()) {
                        for (AccessibilityWindowInfo win : windows) {
                            if (win == null || win == bestWin) {
                                continue;
                            }
                            int winType = win.getType();
                            if (winType != AccessibilityWindowInfo.TYPE_APPLICATION
                                    && winType != AccessibilityWindowInfo.TYPE_SYSTEM) {
                                continue;
                            }
                            pkg = collectFromWindow(win, nodes, pkg);
                            if (!nodes.isEmpty()) {
                                break;
                            }
                        }
                    }
                } finally {
                    for (AccessibilityWindowInfo win : windows) {
                        if (win != null) {
                            try {
                                win.recycle();
                            } catch (Throwable ignored) {
                            }
                        }
                    }
                }
            }
        }

        StringBuilder sb = new StringBuilder(Math.max(256, nodes.size() * 96));
        sb.append("{\"seq\":").append(seq)
                .append(",\"ts\":").append(ts)
                .append(",\"pkg\":\"");
        appendJsonEscaped(sb, pkg);
        sb.append("\",\"nodes\":[");

        for (int i = 0; i < nodes.size(); i++) {
            if (i > 0) {
                sb.append(',');
            }
            NodeEntry n = nodes.get(i);
            sb.append("{\"id\":\"");
            appendJsonEscaped(sb, n.id);
            sb.append("\",\"cls\":\"");
            appendJsonEscaped(sb, n.cls);
            sb.append("\",\"t\":\"");
            appendJsonEscaped(sb, n.text);
            sb.append("\",\"d\":\"");
            appendJsonEscaped(sb, n.desc);
            sb.append("\",\"b\":[").append(n.left).append(',').append(n.top)
                    .append(',').append(n.right).append(',').append(n.bottom)
                    .append("],\"cx\":").append(n.cx)
                    .append(",\"cy\":").append(n.cy)
                    .append(",\"c\":").append(n.clickable)
                    .append(",\"e\":").append(n.editable)
                    .append(",\"s\":").append(n.scrollable)
                    .append(",\"v\":").append(n.visible)
                    .append('}');
        }
        sb.append("]}");

        String json = sb.toString();
        return new Snapshot(seq, ts, pkg, nodes, json, json.getBytes(StandardCharsets.UTF_8));
    }

    private String collectFromWindow(AccessibilityWindowInfo win, List<NodeEntry> nodes, String currentPkg) {
        AccessibilityNodeInfo winRoot = null;
        try {
            winRoot = win.getRoot();
            if (winRoot == null) {
                return currentPkg;
            }
            CharSequence pkgCs = winRoot.getPackageName();
            if (pkgCs != null && pkgCs.length() > 0) {
                currentPkg = pkgCs.toString();
            }
            collectNodes(winRoot, nodes, new Rect());
        } catch (Throwable ignored) {
        } finally {
            if (winRoot != null) {
                try {
                    winRoot.recycle();
                } catch (Throwable ignored) {
                }
            }
        }
        return currentPkg;
    }

    private void collectNodes(AccessibilityNodeInfo node, List<NodeEntry> out, Rect rect) {
        if (node == null) {
            return;
        }
        node.getBoundsInScreen(rect);

        String id = shortId(node.getViewIdResourceName());
        String cls = simpleClass(node.getClassName());
        String text = node.getText() != null ? node.getText().toString() : "";
        String desc = node.getContentDescription() != null ? node.getContentDescription().toString() : "";
        boolean clickable = node.isClickable();
        boolean editable = node.isEditable();
        boolean scrollable = node.isScrollable();
        boolean visible = node.isVisibleToUser();

        int cx = (rect.left + rect.right) / 2;
        int cy = (rect.top + rect.bottom) / 2;

        if (!id.isEmpty() || !text.isEmpty() || !desc.isEmpty() || clickable || editable || scrollable) {
            out.add(new NodeEntry(id, cls, text, desc, rect.left, rect.top, rect.right, rect.bottom,
                    cx, cy, clickable, editable, scrollable, visible));
        }

        int childCount = node.getChildCount();
        for (int i = 0; i < childCount; i++) {
            AccessibilityNodeInfo child = null;
            try {
                child = node.getChild(i);
                if (child != null) {
                    collectNodes(child, out, rect);
                }
            } finally {
                if (child != null) {
                    try {
                        child.recycle();
                    } catch (Throwable ignored) {
                    }
                }
            }
        }
    }

    private static NodeEntry findNode(Snapshot snap, String query) {
        if (snap == null || query == null) {
            return null;
        }
        String q = query.trim();
        if (q.isEmpty()) {
            return null;
        }
        boolean byId = q.startsWith("#");
        String needle = (byId ? q.substring(1) : q).toLowerCase(Locale.ROOT);
        if (needle.isEmpty()) {
            return null;
        }

        NodeEntry best = null;
        int bestScore = -1;

        for (NodeEntry n : snap.nodes) {
            int matchRank = 0;
            if (byId) {
                String idLower = n.id.toLowerCase(Locale.ROOT);
                if (idLower.equals(needle)) {
                    matchRank = 2;
                } else if (!idLower.isEmpty() && idLower.contains(needle)) {
                    matchRank = 1;
                }
            } else {
                String tLower = n.text.toLowerCase(Locale.ROOT);
                String dLower = n.desc.toLowerCase(Locale.ROOT);
                if (tLower.equals(needle) || dLower.equals(needle)) {
                    matchRank = 2;
                } else if (tLower.contains(needle) || dLower.contains(needle)) {
                    matchRank = 1;
                }
            }
            if (matchRank == 0) {
                continue;
            }
            int score = matchRank * 10 + (n.visible ? 100 : 0) + (n.clickable ? 2 : 0);
            if (score > bestScore) {
                bestScore = score;
                best = n;
            }
        }
        return best;
    }

    private static String shortId(String resName) {
        if (resName == null || resName.isEmpty()) {
            return "";
        }
        int slash = resName.lastIndexOf('/');
        return slash >= 0 ? resName.substring(slash + 1) : resName;
    }

    private static String simpleClass(CharSequence cls) {
        if (cls == null) {
            return "";
        }
        String s = cls.toString();
        int dot = s.lastIndexOf('.');
        return dot >= 0 ? s.substring(dot + 1) : s;
    }

    private static void appendJsonEscaped(StringBuilder sb, String s) {
        if (s == null || s.isEmpty()) {
            return;
        }
        int len = s.length();
        for (int i = 0; i < len; i++) {
            char c = s.charAt(i);
            switch (c) {
                case '"':
                    sb.append("\\\"");
                    break;
                case '\\':
                    sb.append("\\\\");
                    break;
                case '\b':
                    sb.append("\\b");
                    break;
                case '\f':
                    sb.append("\\f");
                    break;
                case '\n':
                    sb.append("\\n");
                    break;
                case '\r':
                    sb.append("\\r");
                    break;
                case '\t':
                    sb.append("\\t");
                    break;
                default:
                    if (c < 0x20) {
                        sb.append(String.format(Locale.ROOT, "\\u%04x", (int) c));
                    } else {
                        sb.append(c);
                    }
                    break;
            }
        }
    }

    private static final class ClientConn {
        final Socket socket;
        final DataInputStream in;
        final DataOutputStream out;
        final Object writeLock = new Object();
        final AtomicBoolean closed = new AtomicBoolean(false);

        ClientConn(Socket socket) throws IOException {
            this.socket = socket;
            this.in = new DataInputStream(new BufferedInputStream(socket.getInputStream(), 65536));
            this.out = new DataOutputStream(new BufferedOutputStream(socket.getOutputStream(), 65536));
        }

        void writeFrame(byte msgType, int reqId, byte[] payload) throws IOException {
            int pLen = payload != null ? payload.length : 0;
            int totalLen = 1 + 4 + pLen;
            synchronized (writeLock) {
                out.writeInt(totalLen);
                out.writeByte(msgType);
                out.writeInt(reqId);
                if (pLen > 0) {
                    out.write(payload);
                }
                out.flush();
            }
        }

        boolean isClosed() {
            return closed.get() || socket.isClosed();
        }

        void closeQuietly() {
            if (closed.compareAndSet(false, true)) {
                try {
                    socket.close();
                } catch (IOException ignored) {
                }
            }
        }
    }

    private static final class Snapshot {
        final long seq;
        final long ts;
        final String pkg;
        final List<NodeEntry> nodes;
        final String json;
        final byte[] jsonBytes;

        Snapshot(long seq, long ts, String pkg, List<NodeEntry> nodes, String json, byte[] jsonBytes) {
            this.seq = seq;
            this.ts = ts;
            this.pkg = pkg;
            this.nodes = nodes;
            this.json = json;
            this.jsonBytes = jsonBytes;
        }
    }

    private static final class NodeEntry {
        final String id;
        final String cls;
        final String text;
        final String desc;
        final int left, top, right, bottom;
        final int cx, cy;
        final boolean clickable, editable, scrollable, visible;

        NodeEntry(String id, String cls, String text, String desc,
                  int left, int top, int right, int bottom,
                  int cx, int cy, boolean clickable, boolean editable,
                  boolean scrollable, boolean visible) {
            this.id = id;
            this.cls = cls;
            this.text = text;
            this.desc = desc;
            this.left = left;
            this.top = top;
            this.right = right;
            this.bottom = bottom;
            this.cx = cx;
            this.cy = cy;
            this.clickable = clickable;
            this.editable = editable;
            this.scrollable = scrollable;
            this.visible = visible;
        }
    }
}
