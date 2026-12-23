package dev.aero.u2;

import android.accessibilityservice.AccessibilityServiceInfo;
import android.app.UiAutomation;
import android.content.Context;
import android.graphics.Rect;
import android.net.LocalServerSocket;
import android.net.LocalSocket;
import android.os.HandlerThread;
import android.os.Looper;
import android.os.Process;
import android.view.accessibility.AccessibilityEvent;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.accessibility.AccessibilityWindowInfo;

import java.io.BufferedReader;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.lang.reflect.Constructor;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.LinkedList;
import java.util.List;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * AeroU2Main — Zero-install resident Android UI hierarchy & Toast agent (< 20 KB DEX).
 *
 * Launched directly from /data/local/tmp (0444 read-only for Android 14+ Safer DCL) via:
 *   CLASSPATH=/data/local/tmp/aero-u2.dex app_process /data/local/tmp dev.aero.u2.AeroU2Main
 *
 * Exposes a minimal HTTP/1.1 interface on abstract Unix socket `localabstract:aero_u2`:
 *   - GET  /ping              -> live UiAutomation health & PID check (503 if disconnected)
 *   - GET  /dump?waitIdle=0   -> fast non-blocking UI hierarchy XML (auto-reconnects if evicted)
 *   - GET  /toasts?clear=0|1  -> JSON array of recent Toast / notification events
 *   - POST /shutdown          -> clean UiAutomation disconnect and exit
 */
public final class AeroU2Main {
    private static final String VERSION = "0.3.0";
    private static final String DEFAULT_SOCKET = "aero_u2";
    private static final int FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES = 1;
    private static final int MAX_TOASTS = 50;
    private static final int MAX_NODES = 4096;

    private static final Object TOAST_LOCK = new Object();
    private static final Object AUTOMATION_LOCK = new Object();
    private static final LinkedList<ToastRecord> TOASTS = new LinkedList<ToastRecord>();
    private static final AtomicBoolean RUNNING = new AtomicBoolean(true);
    private static final AtomicBoolean SHUTDOWN_DONE = new AtomicBoolean(false);

    private static volatile UiAutomation uiAutomation;
    private static HandlerThread handlerThread;
    private static LocalServerSocket serverSocket;

    private static final class ToastRecord {
        final String pkg;
        final String text;
        final long tsMs;

        ToastRecord(String pkg, String text, long tsMs) {
            this.pkg = pkg;
            this.text = text;
            this.tsMs = tsMs;
        }
    }

    public static void main(String[] args) {
        String socketName = DEFAULT_SOCKET;
        for (int i = 0; i < args.length; i++) {
            if ("--socket".equals(args[i]) && i + 1 < args.length) {
                socketName = args[++i];
            }
        }

        try {
            prepareProcessEnvironment();
            initUiAutomation();
            serverSocket = new LocalServerSocket(socketName);
            ExecutorService pool = Executors.newFixedThreadPool(4);

            Runtime.getRuntime().addShutdownHook(new Thread(new Runnable() {
                @Override
                public void run() {
                    shutdownQuietly();
                }
            }));

            System.out.println("aero-u2 " + VERSION + " listening on localabstract:" + socketName);
            System.out.flush();

            while (RUNNING.get()) {
                final LocalSocket client;
                try {
                    client = serverSocket.accept();
                } catch (IOException e) {
                    if (!RUNNING.get()) {
                        break;
                    }
                    continue;
                }
                pool.execute(new Runnable() {
                    @Override
                    public void run() {
                        handleClient(client);
                    }
                });
            }
            pool.shutdownNow();
        } catch (Throwable t) {
            System.err.println("aero-u2 fatal: " + t.getClass().getName() + ": " + t.getMessage());
            System.exit(1);
        } finally {
            shutdownQuietly();
        }
    }

    private static void prepareProcessEnvironment() {
        try {
            if (Looper.getMainLooper() == null) {
                Looper.prepareMainLooper();
            }
        } catch (Throwable ignored) {
        }
        // Best-effort hidden API exemption for Android 9–16 (API 28–36) shell app_process.
        try {
            Method forName = Class.class.getDeclaredMethod("forName", String.class);
            Method getDeclaredMethod = Class.class.getDeclaredMethod("getDeclaredMethod", String.class, Class[].class);
            Class<?> vmRuntimeClass = (Class<?>) forName.invoke(null, "dalvik.system.VMRuntime");
            Method getRuntime = (Method) getDeclaredMethod.invoke(vmRuntimeClass, "getRuntime", new Class<?>[0]);
            Method setHiddenApiExemptions = (Method) getDeclaredMethod.invoke(vmRuntimeClass, "setHiddenApiExemptions", new Class<?>[]{String[].class});
            Object vmRuntime = getRuntime.invoke(null);
            setHiddenApiExemptions.invoke(vmRuntime, new Object[]{new String[]{"L"}});
        } catch (Throwable ignored) {
        }
    }

    private static void initUiAutomation() throws Exception {
        synchronized (AUTOMATION_LOCK) {
            disconnectAutomationLocked();

            if (handlerThread == null || !handlerThread.isAlive()) {
                handlerThread = new HandlerThread("AeroU2Handler");
                handlerThread.start();
            }
            Looper looper = handlerThread.getLooper();

            Class<?> connClazz = Class.forName("android.app.UiAutomationConnection");
            Object conn = connClazz.getDeclaredConstructor().newInstance();
            Class<?> iConnClazz = Class.forName("android.app.IUiAutomationConnection");

            UiAutomation created = instantiateUiAutomation(looper, iConnClazz, conn);
            connectUiAutomation(created);

            try {
                AccessibilityServiceInfo info = created.getServiceInfo();
                if (info != null) {
                    info.flags |= AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
                            | AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS;
                    created.setServiceInfo(info);
                }
            } catch (Throwable ignored) {
            }

            created.setOnAccessibilityEventListener(new UiAutomation.OnAccessibilityEventListener() {
                @Override
                public void onAccessibilityEvent(AccessibilityEvent event) {
                    if (event == null) {
                        return;
                    }
                    if (event.getEventType() == AccessibilityEvent.TYPE_NOTIFICATION_STATE_CHANGED) {
                        List<CharSequence> texts = event.getText();
                        if (texts == null || texts.isEmpty()) {
                            return;
                        }
                        StringBuilder sb = new StringBuilder();
                        for (CharSequence cs : texts) {
                            if (cs != null && cs.length() > 0) {
                                if (sb.length() > 0) {
                                    sb.append(' ');
                                }
                                sb.append(cs);
                            }
                        }
                        String msg = sb.toString().trim();
                        if (msg.isEmpty()) {
                            return;
                        }
                        String pkg = event.getPackageName() != null ? event.getPackageName().toString() : "";
                        synchronized (TOAST_LOCK) {
                            TOASTS.addLast(new ToastRecord(pkg, msg, System.currentTimeMillis()));
                            while (TOASTS.size() > MAX_TOASTS) {
                                TOASTS.removeFirst();
                            }
                        }
                    }
                }
            });
            uiAutomation = created;
        }
    }

    private static UiAutomation instantiateUiAutomation(Looper looper, Class<?> iConnClazz, Object conn) throws Exception {
        try {
            Constructor<UiAutomation> ctor = UiAutomation.class.getDeclaredConstructor(Looper.class, iConnClazz);
            ctor.setAccessible(true);
            return ctor.newInstance(looper, conn);
        } catch (Throwable ignored) {
        }
        try {
            Constructor<UiAutomation> ctor = UiAutomation.class.getDeclaredConstructor(int.class, Looper.class, iConnClazz);
            ctor.setAccessible(true);
            return ctor.newInstance(0, looper, conn);
        } catch (Throwable ignored) {
        }
        Class<?> atClazz = Class.forName("android.app.ActivityThread");
        Method sysMain = atClazz.getDeclaredMethod("systemMain");
        sysMain.setAccessible(true);
        Object at = sysMain.invoke(null);
        Method getSysCtx = atClazz.getDeclaredMethod("getSystemContext");
        getSysCtx.setAccessible(true);
        Context sysCtx = (Context) getSysCtx.invoke(at);
        Constructor<UiAutomation> ctor = UiAutomation.class.getDeclaredConstructor(Context.class, iConnClazz);
        ctor.setAccessible(true);
        return ctor.newInstance(sysCtx, conn);
    }

    private static void connectUiAutomation(UiAutomation automation) throws Exception {
        // Prefer connect(FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES) on API 24+ so we coexist peacefully
        // with other accessibility services; fall back to zero-arg connect() if ROM rejects flags.
        try {
            Method connectWithFlags = UiAutomation.class.getDeclaredMethod("connect", int.class);
            connectWithFlags.setAccessible(true);
            connectWithFlags.invoke(automation, FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES);
            return;
        } catch (Throwable ignored) {
        }
        Method connectNoArg = UiAutomation.class.getDeclaredMethod("connect");
        connectNoArg.setAccessible(true);
        connectNoArg.invoke(automation);
    }

    private static void disconnectAutomationLocked() {
        UiAutomation cur = uiAutomation;
        uiAutomation = null;
        if (cur != null) {
            try {
                Method disconnect = UiAutomation.class.getDeclaredMethod("disconnect");
                disconnect.setAccessible(true);
                disconnect.invoke(cur);
            } catch (Throwable ignored) {
            }
        }
    }

    private static boolean isAutomationHealthy() {
        UiAutomation cur = uiAutomation;
        if (cur == null) {
            return false;
        }
        try {
            return cur.getServiceInfo() != null;
        } catch (Throwable t) {
            return false;
        }
    }

    private static void shutdownQuietly() {
        if (!SHUTDOWN_DONE.compareAndSet(false, true)) {
            return;
        }
        RUNNING.set(false);
        if (serverSocket != null) {
            try {
                serverSocket.close();
            } catch (Throwable ignored) {
            }
        }
        synchronized (AUTOMATION_LOCK) {
            disconnectAutomationLocked();
            if (handlerThread != null) {
                try {
                    handlerThread.quitSafely();
                } catch (Throwable ignored) {
                }
            }
        }
    }

    private static void handleClient(LocalSocket client) {
        try {
            client.setSoTimeout(5000);
            BufferedReader br = new BufferedReader(new InputStreamReader(client.getInputStream(), StandardCharsets.UTF_8));
            String reqLine = br.readLine();
            if (reqLine == null || reqLine.trim().isEmpty()) {
                return;
            }
            String line;
            while ((line = br.readLine()) != null && !line.isEmpty()) {
                // drain headers
            }

            String[] parts = reqLine.trim().split("\\s+");
            String method = parts.length > 0 ? parts[0] : "GET";
            String rawPath = parts.length > 1 ? parts[1] : "/";
            String path = rawPath;
            String query = "";
            int qIdx = rawPath.indexOf('?');
            if (qIdx >= 0) {
                path = rawPath.substring(0, qIdx);
                query = rawPath.substring(qIdx + 1);
            }

            OutputStream out = client.getOutputStream();
            if ("/ping".equals(path)) {
                boolean healthy = isAutomationHealthy();
                int code = healthy ? 200 : 503;
                String json = "{\"ok\":" + healthy + ",\"version\":\"" + VERSION + "\",\"pid\":" + Process.myPid() + ",\"connected\":" + healthy + "}";
                writeHTTP(out, code, "application/json; charset=utf-8", json.getBytes(StandardCharsets.UTF_8));
            } else if ("/dump".equals(path)) {
                long waitIdleMs = parseQueryLong(query, "waitIdle", 0L);
                String xml = dumpHierarchyXMLWithReconnect(waitIdleMs);
                if (xml == null) {
                    writeHTTP(out, 503, "application/json; charset=utf-8",
                            "{\"ok\":false,\"error\":\"UiAutomation disconnected or returned empty tree\"}".getBytes(StandardCharsets.UTF_8));
                    return;
                }
                writeHTTP(out, 200, "application/xml; charset=utf-8", xml.getBytes(StandardCharsets.UTF_8));
            } else if ("/toasts".equals(path)) {
                boolean clear = "1".equals(parseQueryString(query, "clear"));
                String json = serializeToastsJSON(clear);
                writeHTTP(out, 200, "application/json; charset=utf-8", json.getBytes(StandardCharsets.UTF_8));
            } else if ("/shutdown".equals(path) && "POST".equalsIgnoreCase(method)) {
                writeHTTP(out, 200, "application/json; charset=utf-8", "{\"ok\":true}".getBytes(StandardCharsets.UTF_8));
                new Thread(new Runnable() {
                    @Override
                    public void run() {
                        try {
                            Thread.sleep(60);
                        } catch (InterruptedException ignored) {
                        }
                        shutdownQuietly();
                        System.exit(0);
                    }
                }).start();
            } else {
                writeHTTP(out, 404, "application/json; charset=utf-8", "{\"ok\":false,\"error\":\"not found\"}".getBytes(StandardCharsets.UTF_8));
            }
        } catch (Throwable ignored) {
        } finally {
            try {
                client.close();
            } catch (Throwable ignored) {
            }
        }
    }

    private static String dumpHierarchyXMLWithReconnect(long waitIdleMs) {
        for (int attempt = 0; attempt < 2; attempt++) {
            try {
                if (!isAutomationHealthy()) {
                    initUiAutomation();
                }
                UiAutomation cur = uiAutomation;
                if (cur == null) {
                    return null;
                }
                if (waitIdleMs > 0) {
                    try {
                        cur.waitForIdle(Math.min(waitIdleMs, 500L), Math.min(waitIdleMs, 2000L));
                    } catch (Throwable ignored) {
                    }
                }
                // Flush stale accessibility cache on Android 13+ (API 33+)
                try {
                    Method clearCache = UiAutomation.class.getMethod("clearCache");
                    clearCache.invoke(cur);
                } catch (Throwable ignored) {
                }
                String xml = dumpHierarchyXML(cur);
                if (xml != null) {
                    return xml;
                }
            } catch (Throwable t) {
                if (attempt == 0) {
                    try {
                        initUiAutomation();
                        continue;
                    } catch (Throwable ignored) {
                    }
                }
                return null;
            }
        }
        return null;
    }

    private static int queryDisplayRotation() {
        try {
            Class<?> dmgClazz = Class.forName("android.hardware.display.DisplayManagerGlobal");
            Method getInst = dmgClazz.getDeclaredMethod("getInstance");
            Object dmg = getInst.invoke(null);
            Method getInfo = dmgClazz.getDeclaredMethod("getDisplayInfo", int.class);
            Object info = getInfo.invoke(dmg, 0);
            if (info != null) {
                return info.getClass().getField("rotation").getInt(info);
            }
        } catch (Throwable ignored) {
        }
        return 0;
    }

    private static String dumpHierarchyXML(UiAutomation cur) {
        List<AccessibilityNodeInfo> roots = new ArrayList<AccessibilityNodeInfo>();
        try {
            List<AccessibilityWindowInfo> windows = cur.getWindows();
            if (windows != null && !windows.isEmpty()) {
                for (AccessibilityWindowInfo win : windows) {
                    if (win == null) {
                        continue;
                    }
                    try {
                        AccessibilityNodeInfo r = win.getRoot();
                        if (r != null) {
                            roots.add(r);
                        }
                    } finally {
                        try {
                            win.recycle();
                        } catch (Throwable ignored) {
                        }
                    }
                }
            }
        } catch (Throwable ignored) {
        }

        if (roots.isEmpty()) {
            AccessibilityNodeInfo active = cur.getRootInActiveWindow();
            if (active != null) {
                roots.add(active);
            }
        }
        if (roots.isEmpty()) {
            return null;
        }

        StringBuilder sb = new StringBuilder(16384);
        sb.append("<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>\n");
        sb.append("<hierarchy rotation=\"").append(queryDisplayRotation()).append("\">\n");
        int[] counter = new int[]{0};
        try {
            for (int i = 0; i < roots.size(); i++) {
                AccessibilityNodeInfo root = roots.get(i);
                writeNodeXML(sb, root, i, counter);
            }
        } finally {
            for (AccessibilityNodeInfo root : roots) {
                try {
                    root.recycle();
                } catch (Throwable ignored) {
                }
            }
        }
        sb.append("</hierarchy>\n");
        return sb.toString();
    }

    private static void writeNodeXML(StringBuilder sb, AccessibilityNodeInfo node, int index, int[] counter) {
        if (node == null || counter[0] >= MAX_NODES) {
            return;
        }
        counter[0]++;

        Rect bounds = new Rect();
        node.getBoundsInScreen(bounds);

        sb.append("<node");
        appendAttr(sb, "index", String.valueOf(index));
        appendAttr(sb, "text", safeCS(node.getText()));
        appendAttr(sb, "resource-id", safeStr(node.getViewIdResourceName()));
        appendAttr(sb, "class", safeCS(node.getClassName()));
        appendAttr(sb, "package", safeCS(node.getPackageName()));
        appendAttr(sb, "content-desc", safeCS(node.getContentDescription()));
        appendAttr(sb, "checkable", String.valueOf(node.isCheckable()));
        appendAttr(sb, "checked", String.valueOf(node.isChecked()));
        appendAttr(sb, "clickable", String.valueOf(node.isClickable()));
        appendAttr(sb, "enabled", String.valueOf(node.isEnabled()));
        appendAttr(sb, "focusable", String.valueOf(node.isFocusable()));
        appendAttr(sb, "focused", String.valueOf(node.isFocused()));
        appendAttr(sb, "scrollable", String.valueOf(node.isScrollable()));
        appendAttr(sb, "long-clickable", String.valueOf(node.isLongClickable()));
        appendAttr(sb, "password", String.valueOf(node.isPassword()));
        appendAttr(sb, "selected", String.valueOf(node.isSelected()));
        appendAttr(sb, "bounds", "[" + bounds.left + "," + bounds.top + "][" + bounds.right + "," + bounds.bottom + "]");

        int childCount = node.getChildCount();
        if (childCount <= 0 || counter[0] >= MAX_NODES) {
            sb.append(" />\n");
            return;
        }
        sb.append(">\n");
        for (int i = 0; i < childCount; i++) {
            if (counter[0] >= MAX_NODES) {
                break;
            }
            AccessibilityNodeInfo child = node.getChild(i);
            if (child != null) {
                try {
                    writeNodeXML(sb, child, i, counter);
                } finally {
                    try {
                        child.recycle();
                    } catch (Throwable ignored) {
                    }
                }
            }
        }
        sb.append("</node>\n");
    }

    private static void appendAttr(StringBuilder sb, String name, String val) {
        sb.append(' ').append(name).append("=\"");
        int len = val.length();
        for (int i = 0; i < len; i++) {
            char c = val.charAt(i);
            // Strip unpaired UTF-16 surrogates and XML-illegal non-characters (0xFFFE/0xFFFF)
            if (Character.isHighSurrogate(c)) {
                if (i + 1 < len && Character.isLowSurrogate(val.charAt(i + 1))) {
                    sb.append(c).append(val.charAt(i + 1));
                    i++;
                }
                continue;
            }
            if (Character.isLowSurrogate(c) || c == 0xFFFE || c == 0xFFFF) {
                continue;
            }
            switch (c) {
                case '&': sb.append("&amp;"); break;
                case '<': sb.append("&lt;"); break;
                case '>': sb.append("&gt;"); break;
                case '"': sb.append("&quot;"); break;
                case '\'': sb.append("&apos;"); break;
                case '\n': sb.append("&#10;"); break;
                case '\r': sb.append("&#13;"); break;
                case '\t': sb.append("&#9;"); break;
                default:
                    if (c >= 0x20) {
                        sb.append(c);
                    }
                    break;
            }
        }
        sb.append('"');
    }

    private static String serializeToastsJSON(boolean clear) {
        List<ToastRecord> copy;
        synchronized (TOAST_LOCK) {
            copy = new ArrayList<ToastRecord>(TOASTS);
            if (clear) {
                TOASTS.clear();
            }
        }
        StringBuilder sb = new StringBuilder();
        sb.append('[');
        for (int i = 0; i < copy.size(); i++) {
            if (i > 0) {
                sb.append(',');
            }
            ToastRecord r = copy.get(i);
            sb.append("{\"packageName\":\"").append(escapeJSON(r.pkg))
              .append("\",\"text\":\"").append(escapeJSON(r.text))
              .append("\",\"timestampMs\":").append(r.tsMs).append('}');
        }
        sb.append(']');
        return sb.toString();
    }

    private static String escapeJSON(String s) {
        if (s == null) {
            return "";
        }
        StringBuilder sb = new StringBuilder(s.length() + 8);
        int len = s.length();
        for (int i = 0; i < len; i++) {
            char c = s.charAt(i);
            if (Character.isHighSurrogate(c)) {
                if (i + 1 < len && Character.isLowSurrogate(s.charAt(i + 1))) {
                    sb.append(c).append(s.charAt(i + 1));
                    i++;
                }
                continue;
            }
            if (Character.isLowSurrogate(c)) {
                continue;
            }
            switch (c) {
                case '\\': sb.append("\\\\"); break;
                case '"': sb.append("\\\""); break;
                case '\n': sb.append("\\n"); break;
                case '\r': sb.append("\\r"); break;
                case '\t': sb.append("\\t"); break;
                default:
                    if (c >= 0x20) {
                        sb.append(c);
                    }
                    break;
            }
        }
        return sb.toString();
    }

    private static String safeCS(CharSequence cs) {
        return cs == null ? "" : cs.toString();
    }

    private static String safeStr(String s) {
        return s == null ? "" : s;
    }

    private static String parseQueryString(String query, String key) {
        if (query == null || query.isEmpty()) {
            return "";
        }
        String[] pairs = query.split("&");
        for (String pair : pairs) {
            int eq = pair.indexOf('=');
            if (eq > 0 && key.equals(pair.substring(0, eq))) {
                return pair.substring(eq + 1);
            }
        }
        return "";
    }

    private static long parseQueryLong(String query, String key, long def) {
        String v = parseQueryString(query, key);
        if (v.isEmpty()) {
            return def;
        }
        try {
            return Long.parseLong(v);
        } catch (NumberFormatException e) {
            return def;
        }
    }

    private static void writeHTTP(OutputStream out, int status, String contentType, byte[] body) throws IOException {
        String reason = status == 200 ? "OK" : (status == 503 ? "Service Unavailable" : "Not Found");
        ByteArrayOutputStream hdr = new ByteArrayOutputStream();
        String head = "HTTP/1.1 " + status + " " + reason + "\r\n"
                + "Content-Type: " + contentType + "\r\n"
                + "Content-Length: " + body.length + "\r\n"
                + "Connection: close\r\n\r\n";
        hdr.write(head.getBytes(StandardCharsets.UTF_8));
        hdr.write(body);
        out.write(hdr.toByteArray());
        out.flush();
    }
}
