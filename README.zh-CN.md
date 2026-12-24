<div align="center">

# aero-android

**纯 Go 零 CGO 的 6 合 1 Android 控制引擎：ADB Smart Socket、60fps Scrcpy + 48kHz 音频多标签 WebCodecs 流池、零装包常驻 `aero-u2.dex`、内嵌中文 IME、WebView CDP、CLI、Go SDK 与 24 工具 MCP Server**

*单文件 ~7.7 MB · 零 Python · 零 Node.js · 零 Java · 100% 纯离线零遥测 · AGPLv3*

[**`English`**](./README.md) | **`简体中文`**

</div>

---

## 为什么做 `aero-android`？

传统控制一台 Android 真机做开发调试、CI 回归与 AI Agent 操控，往往要同时拼装六套割裂工具与多套运行时（命令行桥、桌面投屏窗口、Python 自动化常驻、第三方中文键盘 APK、浏览器 WebView 调试器以及 Node.js MCP 包装层）。

**`aero-android`** 把整套底层能力融合进一个 **~7.7 MB** 零 CGO 纯 Go 单文件二进制，同时面向 **人类开发者、CI 流水线、Go 服务与 AI Agent**：

- **纯 Go ADB 5037 Smart Socket &amp; SYNC 协议（`pkg/adb`）**
  - 零子进程开销直连 ADB 5037 协议，支持 `DialDeviceService` 直拨设备 `localabstract:` 抽象套接字（无需宿主机临时端口转发），跨 Docker 容器直连宿主机 ADB（`AEROTEST_ADB_SERVER_ADDR=host.docker.internal:5037`）。
- **60fps H.264 + 48kHz 音频多标签 WebCodecs 流池（`pkg/scrcpy` + `pkg/streampool`）**
  - 内嵌 SHA-256 校验的 `scrcpy-server v2.7`，内置 **4 级编码器自动降级（直至老机 `screencap` JPEG 兜底）** 与国产 ROM `INJECT_EVENTS SecurityException` 自动触控降级。
  - 同一台手机打开 N 个浏览器标签页共享 **1 条**硬件音视频流，自动缓存 SPS/PPS + GOP + `AudioConfig` 秒出画面，内置 **WebM 录屏** 与 **多机 Grid Wall 监控墙**。
- **零装包常驻 `aero-u2.dex`（14 KB）+ 4 引擎 UI 树熔断降级（`tools/aero-u2-agent`）**
  - 内嵌自研 **14 KB** 纯轻量 DEX，推送到 `/data/local/tmp/aero-u2.dex` 通过 `app_process` 启动——**零 APK 安装**，彻底绕过国产 ROM 装包确认弹窗。
  - 以 `FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES` 共存模式接入 `UiAutomation`，通过 `localabstract:aero_u2` 提供 `GET /dump?waitIdle=0`（**~80–200ms 毫秒级抓树**，直播/倒计时/轮播页永不卡死）以及 **实时 Toast 捕获**（`GET /toasts`）。
  - 完整 4 级熔断降级链路：`aero-u2.dex` → `yadb` → `uiautomator dump --compressed` → `dumpsys activity top`。
- **内嵌中文无损 IME（`AeroTestIME`）+ 内置 WebView CDP（`pkg/webview`）**
  - Base64 广播无损输入任意中文/Emoji 与剪贴板，自动配置国产 ROM `appops`/`deviceidle` 防冻结白名单，用完自动还原用户原输入法。
  - 自动扫描 `/proc/net/unix` 发现 `webview_devtools_remote_<pid>` / `chrome_devtools_remote*`，通过 `localabstract:` 零端口转发直连 CDP WebSocket，支持页面列表、JS 求值与结构化 CDP 命令。
- **AI 原生 24 工具 MCP Server + `#E1` 索引与 `STALE_SNAPSHOT` 防弹窗误触（`aero-android mcp`）**
  - 智能感知本机运行中的 `aero-android up` 并共享实时 60fps 流池，未启远控台时自动无头 `stdio` 直连真机。
  - 每次抓树生成 `#E1..#En` 极简编号与 `snapshotId`，操作携带 `expectedSnapshotId` 遇突发弹窗立刻返回 `STALE_SNAPSHOT` 阻断误触。

---

## 快速上手

### 1. 多种安装方式（`npx` / Homebrew / Scoop / 一键脚本 / Go）

```bash
# 方式 A：npx 零安装直启
npx -y aero-android up
# 国内加速源：
npx --registry=https://registry.npmmirror.com -y aero-android up

# 方式 B：Homebrew（macOS / Linux）
brew install yingshuaichen/tap/aero-android

# 方式 C：Windows Scoop
scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket
scoop install aero-android

# 方式 D：一键脚本（macOS / Linux，内置 SHA-256 校验与国内镜像自动兜底）
curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-android/main/scripts/install.sh | sh

# 方式 E：Windows PowerShell
irm https://raw.githubusercontent.com/yingshuaichen/aero-android/main/scripts/install.ps1 | iex

# 方式 F：Go 直接安装（国内可配 GOPROXY=https://goproxy.cn,direct）
go install github.com/yingshuaichen/aero-android/cmd/aero-android@latest
```

或从源码零依赖编译（仅需 Go 1.24+，零 CGO）：

```bash
git clone https://github.com/yingshuaichen/aero-android.git
cd aero-android
make build
```

### 2. 启动 60fps 多标签 Web 远控台、控件树/WebView 检视器与 HTTP MCP

```bash
npx -y aero-android up
# 自动打开 http://127.0.0.1:8787
#   - 60fps WebCodecs GPU H.264 + 48kHz WebAudio 2ch 实时远控
#   - 多标签共享流池 + 多机 Grid Wall 监控墙 + WebM 录屏
#   - 右侧内置 #E1 控件树高亮器 + Android WebView CDP 控制台
#   - 同时在 http://127.0.0.1:8787/api/v1/mcp 暴露 Streamable HTTP MCP
```

### 3. 一行接入国内外主流 AI 编程工具与 MCP 客户端

```bash
# 支持：cursor | claude-code | claude-desktop | codex | antigravity | trae | trae-cn |
#      windsurf | vscode | cline | roo-code | kiro | gemini-cli | qwen-code | opencode | cherry-studio
npx -y aero-android mcp install --client cursor --npx
npx -y aero-android mcp install --client claude-code --npx
npx -y aero-android mcp install --client trae-cn --npx
npx -y aero-android mcp install --client antigravity --npx
npx -y aero-android mcp install --client windsurf --npx

# 安装官方 SKILL.md（支持 codex | claude-code | antigravity | cursor | trae | windsurf | gemini-cli | qwen-code | opencode | agents | dir）
npx -y aero-android skill install --target agents
```

也可直接复制零安装 MCP JSON 粘贴到任意客户端（Cursor、Claude Desktop、Trae / Trae CN、Windsurf、Cline、Cherry Studio 等）：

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

### 4. 日常 CLI 与 CI 自动化命令

```bash
aero-android doctor                                 # 一键体检 ADB 5037 / scrcpy / aero-u2 / IME / 国产 ROM 权限
aero-android devices --json                         # 列出在线 Android 设备
aero-android wireless --port 5555                   # 一键把 USB 设备切换为 Wi-Fi 无线调试

aero-android ui-tree --json                         # 毫秒级抓树（aero-u2 -> yadb -> uiautomator -> dumpsys）
aero-android tap --snapshot snap_xxxxxxxx #E1       # 带防弹窗误触护栏的精准点击
aero-android input --ref #E2 "你好 Android"          # 内嵌 IME 无损中文输入
aero-android u2 toasts                              # 拉取零装包常驻 aero-u2 捕获的实时 Toast

aero-android app install ./app-debug.apk            # `pm install -r -t -g` 智能装包
aero-android app launch com.example.demo            # 智能主入口评分启动
aero-android app clear com.example.demo             # 一键清数据
aero-android webview ls                             # 发现 Android WebView / Chrome 页面
aero-android webview eval "document.title"          # 零端口转发 CDP 执行页面 JS
aero-android logs --filter "ActivityManager" --lines 120
aero-android file push ./mock.json /sdcard/Download
```

### 5. 作为纯 Go SDK 嵌入企业平台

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
	fmt.Println("在线 Android 设备数:", len(devices))

	tree, _ := mgr.DumpUI(ctx, "")
	_, _ = mgr.TapRef(ctx, tree.Serial, "#E1", tree.SnapshotID)
}
```

---

## Aero 开源移动底层驱动矩阵

| 项目 | 目标平台 | 核心能力 |
| :--- | :--- | :--- |
| **[aero-android](https://github.com/yingshuaichen/aero-android)** | **Android 5–16+** | 纯 Go ADB Smart Socket + 60fps Scrcpy + 零装包常驻 `aero-u2.dex` + IME + WebView CDP + 24 工具 MCP |
| **[aero-harmony](https://github.com/yingshuaichen/aero-harmony)** | **HarmonyOS NEXT (API 12+)** | 纯 Go `hdc` + `uitest` 长连接 RPC + ArkWeb CDP + 折叠屏自适应 + 23 工具 MCP |
| **[aero-ios](https://github.com/yingshuaichen/aero-ios)** | **iOS 15–27+ 与模拟器** | 纯 Go `usbmuxd` + CoreMediaIO 60fps/48kHz 音视频流池 + RSD/DTX + WDA + WebKit + MCP |

---

## 开源协议与商业双授权

`aero-android` 采用 **GNU Affero General Public License v3.0（[AGPL-3.0](./LICENSE)）** 协议开源：

- 个人使用、学习研究、开源项目及企业内部开发/测试使用完全免费开放；
- 如需在闭源商业 SaaS、公有云真机房或商业闭源产品中集成而免除 AGPLv3 开源义务，欢迎联系作者获取商业授权。

---

## 由 AeroTest 团队开源与维护

`aero-android` 剥离并开源自 **[AeroTest](https://github.com/yingshuaichen/aerotest)**（[中文官方文档](https://yingshuaichen.github.io/aerotest/zh/)）。

如果你需要覆盖 **Android + iOS + HarmonyOS NEXT（鸿蒙）** 三端的一体化 AI 真机测试与诊断工作台（含 AI 三联总控台、验证码/密码页 4 态互斥人工接管、自然录制与页面多模元素库、纯 Go 图像兜底、零 Root 性能示波器 + USB 零配抓包 + 自然语言接口 Mock、多机并发回归与团队局域网协作），欢迎体验 **[AeroTest](https://github.com/yingshuaichen/aerotest)**。
