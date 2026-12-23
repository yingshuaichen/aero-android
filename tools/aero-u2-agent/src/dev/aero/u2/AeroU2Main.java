package dev.aero.u2;

import android.accessibilityservice.AccessibilityServiceInfo;
import android.app.UiAutomation;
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
 * AeroU2Main — Zero-install resident Android UI hierarchy & Toast agent (< 30 KB DEX).
 *
 * Launched directly from /data/local/tmp via:
 *   CLASSPATH=/data/local/tmp/aero-u2.dex app_process /data/local/tmp dev.aero.u2.AeroU2Main
 *
 * Exposes a minimal HTTP/1.1 interface on abstract Unix socket `localabstract:aero_u2`:
 *   - GET  /ping              -> health & connection status
 *   - GET  /dump?waitIdle=0   -> fast non-blocking UI hierarchy XML (avoids waitForIdle hangs)
 *   - GET  /toasts            -> JSON array of recent Toast / notification events
 *   - POST /shutdown          -> clean UiAutomation disconnect and exit
 */
public final class AeroU2Main {
    private static final String VERSION = "0.2.0";
    private static final String DEFAULT_SOCKET = "aero_u2";
    private static final int FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES = 1;
    private static final int MAX_TOASTS = 50;
    private static final int MAX_NODES = 4096;

    private static final Object TOAST_LOCK = new Object();
    private static final LinkedList<ToastRecord> TOASTS = new LinkedList<ToastRecord>();
    private static final AtomicBoolean RUNNING = new AtomicBoolean(true);

    private static UiAutomation uiAutomation;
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
            initUiAutomation();
            serverSocket = new LocalServerSocket(socketName);
            ExecutorService pool = Executors.newCachedThreadPool();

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

    private static void initUiAutomation() throws Exception {
        handlerThread = new HandlerThread("AeroU2Handler");
        handlerThread.start();
        Looper looper = handlerThread.getLooper();

        Class<?> connClazz = Class.forName("android.app.UiAutomationConnection");
        Object conn = connClazz.getDeclaredConstructor().newInstance();

        Class<?> iConnClazz = Class.forName("android.app.IUiAutomationConnection");
        Constructor<UiAutomation> ctor = UiAutomation.class.getDeclaredConstructor(Looper.class, iConnClazz);
        ctor.setAccessible(true);
        uiAutomation = ctor.newInstance(looper, conn);

        // Prefer connect(FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES) on API 24+ so we coexist peacefully
        // with other accessibility services instead of killing them.
        boolean connected = false;
        try {
            Method connectWithFlags = UiAutomation.class.getDeclaredMethod("connect", int.class);
            connectWithFlags.setAccessible(true);
            connectWithFlags.invoke(uiAutomation, FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES);
            connected = true;
        } catch (NoSuchMethodException ignored) {
            // Fall through to legacy zero-arg connect()
        }
        if (!connected) {
            Method connectNoArg = UiAutomation.class.getDeclaredMethod("connect");
            connectNoArg.setAccessible(true);
            connectNoArg.invoke(uiAutomation);
        }

        try {
            AccessibilityServiceInfo info = uiAutomation.getServiceInfo();
            if (info != null) {
                info.flags |= AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
                        | AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS
                        | AccessibilityServiceInfo.FLAG_INCLUDE_NOT_IMPORTANT_VIEWS;
                uiAutomation.setServiceInfo(info);
            }
        } catch (Throwable ignored) {
        }

        uiAutomation.setOnAccessibilityEventListener(new UiAutomation.OnAccessibilityEventListener() {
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
    }

    private static void shutdownQuietly() {
        RUNNING.set(false);
        if (serverSocket != null) {
            try {
                serverSocket.close();
            } catch (Throwable ignored) {
            }
        }
        if (uiAutomation != null) {
            try {
                Method disconnect = UiAutomation.class.getDeclaredMethod("disconnect");
                disconnect.setAccessible(true);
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

    private static void handleClient(LocalSocket client) {
        try {
            client.setSoTimeout(5000);
            BufferedReader br = new BufferedReader(new InputStreamReader(client.getInputStream(), StandardCharsets.UTF_8));
            String reqLine = br.readLine();
            if (reqLine == null || reqLine.trim().isEmpty()) {
                return;
            }
            // Drain headers
            String line;
            while ((line = br.readLine()) != null && !line.isEmpty()) {
                // skip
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
                String json = "{\"ok\":true,\"version\":\"" + VERSION + "\",\"pid\":" + Process.myPid() + ",\"connected\":" + (uiAutomation != null) + "}";
                writeHTTP(out, 200, "application/json; charset=utf-8", json.getBytes(StandardCharsets.UTF_8));
            } else if ("/dump".equals(path)) {
                long waitIdleMs = parseQueryLong(query, "waitIdle", 0L);
                if (waitIdleMs > 0 && uiAutomation != null) {
                    try {
                        uiAutomation.waitForIdle(Math.min(waitIdleMs, 500L), Math.min(waitIdleMs, 2000L));
                    } catch (Throwable ignored) {
                    }
                }
                String xml = dumpHierarchyXML();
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

    private static String dumpHierarchyXML() {
        List<AccessibilityNodeInfo> roots = new ArrayList<AccessibilityNodeInfo>();
        try {
            List<AccessibilityWindowInfo> windows = uiAutomation.getWindows();
            if (windows != null && !windows.isEmpty()) {
                for (AccessibilityWindowInfo win : windows) {
                    if (win == null) {
                        continue;
                    }
                    AccessibilityNodeInfo r = win.getRoot();
                    if (r != null) {
                        roots.add(r);
                    }
                }
            }
        } catch (Throwable ignored) {
        }

        if (roots.isEmpty()) {
            AccessibilityNodeInfo active = uiAutomation.getRootInActiveWindow();
            if (active != null) {
                roots.add(active);
            }
        }

        StringBuilder sb = new StringBuilder(16384);
        sb.append("<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>\n");
        sb.append("<hierarchy rotation=\"0\">\n");
        int[] counter = new int[]{0};
        for (int i = 0; i < roots.size(); i++) {
            AccessibilityNodeInfo root = roots.get(i);
            writeNodeXML(sb, root, i, counter);
            try {
                root.recycle();
            } catch (Throwable ignored) {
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
        if (childCount <= 0) {
            sb.append(" />\n");
            return;
        }
        sb.append(">\n");
        for (int i = 0; i < childCount; i++) {
            AccessibilityNodeInfo child = node.getChild(i);
            if (child != null) {
                writeNodeXML(sb, child, i, counter);
                try {
                    child.recycle();
                } catch (Throwable ignored) {
                }
            }
        }
        sb.append("</node>\n");
    }

    private static void appendAttr(StringBuilder sb, String name, String val) {
        sb.append(' ').append(name).append("=\"");
        for (int i = 0; i < val.length(); i++) {
            char c = val.charAt(i);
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
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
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
        String reason = status == 200 ? "OK" : "Not Found";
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
