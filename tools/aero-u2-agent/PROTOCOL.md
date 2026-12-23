# `aero-u2.dex` Open Protocol Specification (`localabstract:aero_u2`)

`aero-u2.dex` is a lightweight (< 15 KB) zero-install Android UI hierarchy and Toast resident daemon embedded directly inside `aero-android`.

## Design Goals

1. **Zero APK Installation**: Pushed directly to `/data/local/tmp/aero-u2.dex` and executed via `app_process` — bypassing OEM ROM install confirmation popups (MIUI/HyperOS, ColorOS, OriginOS, EMUI).
2. **Fast Non-Blocking UI Trees (`waitIdle=0`)**: Reads `UiAutomation.getWindows()` / `getRootInActiveWindow()` immediately in **~80–200ms**, never hanging on live video streams, carousels, or countdown timers.
3. **Accessibility Coexistence**: Connects with `FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES (1)` on Android 7+ so existing accessibility services are not suppressed.
4. **Zero Host Ports**: Listens on `localabstract:aero_u2`, dialed directly through pure-Go ADB Smart Socket (`host:transport:<serial>` -> `localabstract:aero_u2`).

## Launch Command

```bash
adb push aero-u2.dex /data/local/tmp/aero-u2.dex
adb shell 'CLASSPATH=/data/local/tmp/aero-u2.dex app_process /data/local/tmp dev.aero.u2.AeroU2Main >/dev/null 2>&1 &'
```

## HTTP/1.1 Endpoints (over `localabstract:aero_u2`)

| Method &amp; Path | Response | Description |
| :--- | :--- | :--- |
| `GET /ping` | `200 application/json` | `{"ok":true,"version":"0.2.0","pid":12345,"connected":true}` |
| `GET /dump?waitIdle=0` | `200 application/xml` | Standard `<hierarchy rotation="0">...</hierarchy>` multi-window UI tree |
| `GET /toasts` (`?clear=1`) | `200 application/json` | Recent Toast / notification events: `[{"packageName":"...","text":"...","timestampMs":...}]` |
| `POST /shutdown` | `200 application/json` | Cleanly disconnects `UiAutomation` and exits |
