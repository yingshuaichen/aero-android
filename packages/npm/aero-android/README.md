# aero-android

Pure-Go 6-in-1 Android control engine: ADB Smart Socket, 60fps Scrcpy + 48kHz audio pool, zero-install aero-u2.dex, CJK IME, WebView CDP & 24-tool MCP server

## Zero-Install Quick Start (`npx`)

```bash
# Start embedded multi-tab Web remote + #E1 inspector + Streamable HTTP MCP
npx -y aero-android up

# Run environment diagnostics
npx -y aero-android doctor

# Register into your AI coding assistant (Cursor / Claude Code / Codex / Trae / Windsurf / Antigravity / VS Code / Cline / OpenCode)
npx -y aero-android mcp install --client cursor --npx
```

### China Mirror (`npmmirror`)

```bash
npx --registry=https://registry.npmmirror.com -y aero-android up
# or install globally
npm install -g aero-android --registry=https://registry.npmmirror.com
```

### Universal MCP JSON (Zero-Install)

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

## Other Installation Channels

- **Homebrew (macOS / Linux)**: `brew install yingshuaichen/tap/aero-android`
- **Scoop (Windows)**: `scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket && scoop install aero-android`
- **Go**: `go install github.com/yingshuaichen/aero-android/cmd/aero-android@latest`
- **GitHub & Full Docs**: https://github.com/yingshuaichen/aero-android
