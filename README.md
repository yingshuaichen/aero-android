<div align="center">

# aero-android

**Pure-Go 6-in-1 Android Control Engine: ADB Smart Socket, 60fps Scrcpy + 48kHz Audio Multi-Tab WebCodecs Pool, Zero-Install `aero-u2.dex`, Embedded CJK IME, WebView CDP, CLI, Go SDK &amp; 24-Tool MCP Server**

*One ~7.7 MB zero-CGO binary · Zero Python · Zero Node.js · Zero Java · 100% Offline &amp; Zero Telemetry · AGPLv3*

[![Go](https://img.shields.io/badge/Go-1.24%2B%20Zero--CGO-00ADD8?logo=go&logoColor=white)](#quick-start)
[![Streaming](https://img.shields.io/badge/Stream-60fps%20H.264%20%2B%2048kHz%20Audio-16a34a)](#60fps-multi-tab-web-remote)
[![Fast UI](https://img.shields.io/badge/UI%20Engine-Zero--Install%20aero--u2.dex%20(14KB)-2563eb)](#zero-install-aero-u2dex)
[![MCP & CLI](https://img.shields.io/badge/AI%20%26%20CLI-24%20MCP%20Tools%20%2B%20SDK-0ea5e9)](#connect-ai-coding-agents)
[![License](https://img.shields.io/badge/License-AGPL--3.0-6366f1)](./LICENSE)

**`English`** | [**`简体中文`**](./README.zh-CN.md)

</div>

---

## Why `aero-android`?

Controlling real Android devices for development, CI regression, and AI coding agents traditionally requires gluing together six disconnected tools and multiple runtimes (CLI bridge, desktop screen caster, Python automation daemon, custom keyboard APK, browser WebView debugger, and Node.js MCP wrapper).

**`aero-android`** replaces the entire stack with **one ~7.7 MB zero-CGO pure-Go binary** serving **humans, CI pipelines, Go services, and AI coding agents**:

- **Pure-Go ADB 5037 Smart Socket &amp; SYNC Protocol (`pkg/adb`)**
  - Speaks ADB's wire protocol directly over TCP with zero subprocess overhead per command.
  - Dials `localabstract:` device sockets directly (`DialDeviceService`) with **zero ephemeral host port forwards** — working seamlessly across Docker containers (`AEROTEST_ADB_SERVER_ADDR=host.docker.internal:5037`).
- **60fps H.264 + 48kHz Audio Multi-Tab WebCodecs Stream Pool (`pkg/scrcpy` + `pkg/streampool`)**
  - Bundles SHA-256 verified `scrcpy-server v2.7` with **4-tier encoder fallback** (hardware profiles down to legacy `screencap` JPEG fallback) and automatic OEM ROM `INJECT_EVENTS SecurityException` touch fallback.
  - Open N browser tabs watching the same Android phone simultaneously — one shared hardware video/audio stream with SPS/PPS + GOP caching, 1500ms refresh grace period, per-viewer backpressure, **WebM recording**, and **Multi-Device Grid Wall**.
- **Zero-Install Resident `aero-u2.dex` (14 KB) + 4-Engine UI Tree Fallback (`tools/aero-u2-agent`)**
  - Embedded 14 KB DEX pushed to `/data/local/tmp/aero-u2.dex` and launched via `app_process` — **zero APK installation** (never blocked by OEM ROM install confirmation popups).
  - Connects with `FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES` so existing accessibility services keep working; serves `GET /dump?waitIdle=0` over `localabstract:aero_u2` in **~80–200ms** (never hanging on live video streams or animations) and streams **real-time Toast events** (`GET /toasts`).
  - Automatic circuit-breaker fallback chain: `aero-u2.dex` → `yadb` → `uiautomator dump --compressed` → `dumpsys activity top`.
- **Embedded UTF-8 / CJK / Emoji IME (`AeroTestIME`) &amp; Built-in WebView CDP (`pkg/webview`)**
  - Lossless Base64 broadcast text &amp; clipboard injection with automatic OEM anti-freeze whitelisting (`appops` + `deviceidle`) and automatic restoration of the user's original keyboard.
  - Scans `/proc/net/unix` for `webview_devtools_remote_<pid>` / `chrome_devtools_remote*`, dials CDP WebSockets directly over `localabstract:` with zero host ports, lists pages, evaluates JS, and executes structured CDP JSON-RPC commands.
- **AI-Native 24-Tool MCP Server with `#E1` Refs &amp; `STALE_SNAPSHOT` Popup Guard (`aero-android mcp`)**
  - Automatically attaches to a running `aero-android up` instance (sharing the live 60fps stream pool) or runs headless over `stdio`.
  - Every `dump_ui_hierarchy` produces compact `#E1..#En` interactive refs and a deterministic `snapshotId`; passing `expectedSnapshotId` on `tap` / `input_text` aborts immediately with `STALE_SNAPSHOT` if an unexpected permission dialog interrupts the screen.

---

## Quick Start

### 1. Install via `npx` / Homebrew / Scoop / One-Line Script / Go

```bash
# Option A: Zero-install via npx
npx -y aero-android up
# China mirror: npx --registry=https://registry.npmmirror.com -y aero-android up

# Option B: Homebrew (macOS & Linux)
brew install yingshuaichen/tap/aero-android

# Option C: Scoop (Windows)
scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket
scoop install aero-android

# Option D: One-line script (macOS / Linux, SHA-256 verified + auto China mirror fallback)
curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-android/main/scripts/install.sh | sh

# Option E: Windows PowerShell
irm https://raw.githubusercontent.com/yingshuaichen/aero-android/main/scripts/install.ps1 | iex

# Option F: Go install (requires Go 1.24+)
go install github.com/yingshuaichen/aero-android/cmd/aero-android@latest
```

Or build from source (requires Go 1.24+, zero CGO):

```bash
git clone https://github.com/yingshuaichen/aero-android.git
cd aero-android
make build
```

### 2. Launch 60fps Multi-Tab Web Remote, `#E1` Inspector, WebView CDP &amp; HTTP MCP

```bash
npx -y aero-android up
# Opens http://127.0.0.1:8787
#   - 60fps WebCodecs GPU H.264 + 48kHz WebAudio 2ch remote control
#   - Multi-Tab Stream Pool + Multi-Device Grid Wall + WebM Recording
#   - Built-in #E1 UI Tree Highlighter + Android WebView CDP Console
#   - Streamable HTTP MCP endpoint at http://127.0.0.1:8787/api/v1/mcp
```

### 3. Connect AI Coding Agents (Global &amp; Domestic MCP Clients)

```bash
# Supported clients: cursor | claude-code | claude-desktop | codex | antigravity | trae | trae-cn |
#                    windsurf | vscode | cline | roo-code | kiro | gemini-cli | qwen-code | opencode | cherry-studio
npx -y aero-android mcp install --client cursor --npx
npx -y aero-android mcp install --client claude-code --npx
npx -y aero-android mcp install --client trae-cn --npx
npx -y aero-android mcp install --client antigravity --npx
npx -y aero-android mcp install --client windsurf --npx

# Install official SKILL.md (codex | claude-code | antigravity | cursor | trae | windsurf | gemini-cli | qwen-code | opencode | agents | dir)
npx -y aero-android skill install --target agents
```

Or paste the zero-install MCP JSON directly:

```json
{
  "mcpServers": {
    "aero-android": {
      "command": "npx",
      "args": ["-y", "aero-android", "mcp"]
    }
  }
}
```

### 4. Everyday CLI &amp; CI Commands

```bash
# Diagnose ADB 5037, embedded scrcpy-server v2.7, aero-u2.dex, IME, USB auth & ROM quirks
aero-android doctor

# List online Android devices & switch USB -> Wi-Fi wireless ADB in one click
aero-android devices --json
aero-android wireless --port 5555

# Fast UI tree (aero-u2 -> yadb -> uiautomator -> dumpsys) + popup-guarded tap
aero-android ui-tree --json
aero-android tap --snapshot snap_xxxxxxxx #E1
aero-android input --ref #E2 "你好 Android 🚀"

# Real-time Toast verification from zero-install aero-u2.dex
aero-android u2 toasts

# App lifecycle, logcat, files & WebView/Chrome CDP
aero-android app install ./app-debug.apk
aero-android app launch com.example.demo
aero-android app clear com.example.demo
aero-android webview ls
aero-android webview eval "document.title"
aero-android logs --filter "ActivityManager" --lines 120
aero-android file push ./mock.json /sdcard/Download
```

### 5. Use as a Pure-Go SDK

```go
package main

import (
	"context"
	"fmt"

	"github.com/yingshuaichen/aero-android/pkg/android"
)

func main() {
	ctx := context.Background()
	mgr := android.NewManager(android.ManagerConfig{EnableU2: true})

	devices, _ := mgr.DiscoverDevices(ctx)
	fmt.Println("Online Android devices:", len(devices))

	tree, _ := mgr.DumpUI(ctx, "")
	_, _ = mgr.TapRef(ctx, tree.Serial, "#E1", tree.SnapshotID)
}
```

---

## Built-In MCP Tools (24 Tools)

| Category | Tools |
| :--- | :--- |
| **Discovery &amp; Health (3)** | `list_devices`, `doctor`, `get_device_status` |
| **Observation &amp; Toasts (3)** | `dump_ui_hierarchy` (`#E1..#En` + `snapshotId`), `capture_screenshot`, `get_toasts` |
| **Interaction (5)** | `tap` (with `#E1` + `expectedSnapshotId` guard or `x, y`), `long_press`, `swipe`, `input_text`, `press_key` |
| **App Lifecycle (6)** | `list_apps`, `install_app`, `launch_app`, `terminate_app`, `uninstall_app`, `clear_app_data` |
| **Diagnostics, Files &amp; Wireless (5)** | `read_device_logs`, `list_files`, `push_file`, `pull_file`, `enable_wireless_adb` |
| **WebView / Chrome CDP (2)** | `list_webviews`, `eval_webview_js` |

---

## Architecture Overview

```text
aero-android/
├── cmd/aero-android/      # Unified CLI + 60fps Web Remote Server + Headless/Smart MCP binary
├── pkg/protocol/          # 12-byte big-endian binary media/control frame wire protocol & Android types
├── pkg/deps/              # Embedded SHA-256 verified scrcpy-server v2.7, AeroTestIME & aero-u2.dex (14KB)
├── pkg/adb/               # Pure-Go ADB 5037 Smart Socket, SYNC, apps, IME, wireless & 4-engine UI dump
├── pkg/scrcpy/            # 60fps H.264 + 48kHz Audio Scrcpy v2.7 session with 4-tier fallback
├── pkg/webview/           # Pure-Go ADB localabstract WebView/Chrome CDP discovery, eval & commands
├── pkg/android/           # Unified high-level Android SDK Manager, ROM doctor & snapshot guard
├── pkg/streampool/        # Multi-tab 60fps H.264 + 48kHz audio fan-out pool (GOP cache + backpressure)
├── pkg/mcp/               # 24-tool MCP Server (stdio + smart proxy + Streamable HTTP) & installers
├── pkg/server/            # REST API, WebSocket multi-tab stream endpoint & embedded WebCodecs Studio
├── skills/aero-android/   # Official AI Coding Agent SKILL.md
└── tools/aero-u2-agent/   # Open-source zero-install resident aero-u2.dex Java source, build.sh & PROTOCOL.md
```

---

## Aero Open-Source Mobile Engine Family

| Project | Target OS | Highlights |
| :--- | :--- | :--- |
| **[aero-android](https://github.com/yingshuaichen/aero-android)** | **Android 5–16+** | Pure-Go ADB Smart Socket + 60fps Scrcpy + zero-install `aero-u2.dex` + IME + WebView CDP + 24-tool MCP |
| **[aero-harmony](https://github.com/yingshuaichen/aero-harmony)** | **HarmonyOS NEXT (API 12+)** | Pure-Go `hdc` + `uitest` daemon RPC + ArkWeb CDP + foldable adaptation + 23-tool MCP |
| **[aero-ios](https://github.com/yingshuaichen/aero-ios)** | **iOS 15–27+ &amp; Simulators** | Pure-Go `usbmuxd` + CoreMediaIO 60fps H.264/48kHz audio + RSD/DTX + WDA + WebKit + MCP |

---

## License &amp; Commercial Dual Licensing

`aero-android` is open-source software licensed under the **GNU Affero General Public License v3.0 ([AGPL-3.0](./LICENSE))**.

- **Free &amp; open** for personal use, research, open-source projects, and internal QA/development.
- If you wish to embed `aero-android` inside a closed-source commercial SaaS, cloud device farm, or proprietary product without AGPLv3 obligations, please contact the author for a commercial license.

---

## Maintained by AeroTest

`aero-android` is extracted from and maintained by **[AeroTest](https://github.com/yingshuaichen/aerotest)** ([Official Docs](https://yingshuaichen.github.io/aerotest/)).

If your team needs an **all-in-one real-device testing &amp; diagnostics workbench** unifying **Android + iOS + HarmonyOS NEXT** with AI multi-pane orchestration, 4-state human takeover on CAPTCHAs/secure screens, zero-code recording, multi-modal page/element libraries, pure-Go template-matching fallback, zero-root performance/HTTP capture &amp; natural-language API mocking, and multi-device CI regression suites, check out **[AeroTest](https://github.com/yingshuaichen/aerotest)**.
