---
name: aero-android
description: Control physical Android devices and emulators via aero-android MCP & CLI using 60fps Scrcpy stream pooling, zero-install aero-u2.dex fast UI trees, #E1 refs, snapshotId anti-popup guards, AeroTestIME CJK input, Toast monitoring, and WebView CDP inspection.
---

# aero-android — AI Coding Agent Real-Android Testing Skill

1. **UI tree first**: Call `dump_ui_hierarchy` to obtain compact `#E1..#En` refs and `snapshotId`. Only call `capture_screenshot` when visual verification is needed.
2. **Guard every tap against popups**: Pass `expectedSnapshotId` on `tap` and `input_text`. If `STALE_SNAPSHOT` is returned, re-dump the tree, dismiss the Android permission/ROM dialog, and resume.
3. **Hybrid WebView H5 pages**: Call `list_webviews` and `eval_webview_js` to inspect Chrome/WebView DOM directly over pure-Go ADB `localabstract` CDP.
4. **Toast & Logcat triage**: Call `get_toasts` to verify transient Toast notifications and `read_device_logs` for crash/ANR stack traces.
