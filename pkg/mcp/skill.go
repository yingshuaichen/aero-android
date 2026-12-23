package mcp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DefaultSkillMarkdown is the embedded official aero-android SKILL.md installed by `aero-android skill install`.
const DefaultSkillMarkdown = `---
name: aero-android
description: Control physical Android devices and emulators via aero-android MCP & CLI using 60fps Scrcpy stream pooling, zero-install aero-u2.dex fast UI trees, #E1 refs, snapshotId anti-popup guards, AeroTestIME CJK input, Toast monitoring, and WebView CDP inspection.
---

# aero-android — AI Coding Agent Real-Android Testing Skill

1. **UI tree first**: Call ` + "`dump_ui_hierarchy`" + ` to obtain compact ` + "`#E1..#En`" + ` refs and ` + "`snapshotId`" + `. Only call ` + "`capture_screenshot`" + ` when visual verification is needed.
2. **Guard every tap against popups**: Pass ` + "`expectedSnapshotId`" + ` on ` + "`tap`" + ` and ` + "`input_text`" + `. If ` + "`STALE_SNAPSHOT`" + ` is returned, re-dump the tree, dismiss the Android permission/ROM dialog, and resume.
3. **Hybrid WebView H5 pages**: Call ` + "`list_webviews`" + ` and ` + "`eval_webview_js`" + ` to inspect Chrome/WebView DOM directly over pure-Go ADB ` + "`localabstract`" + ` CDP.
4. **Toast & Logcat triage**: Call ` + "`get_toasts`" + ` to verify transient Toast notifications and ` + "`read_device_logs`" + ` for crash/ANR stack traces.
`

type SkillInstallOptions struct {
	Target  string // codex | claude-code | antigravity | cursor | trae | dir
	Dir     string
	HomeDir string
}

type SkillInstallResult struct {
	Target     string `json:"target"`
	TargetPath string `json:"targetPath"`
}

func InstallSkill(opts SkillInstallOptions) (SkillInstallResult, error) {
	target := strings.ToLower(strings.TrimSpace(opts.Target))
	if target == "" {
		return SkillInstallResult{}, errors.New("--target is required (codex, claude-code, antigravity, cursor, trae, or dir)")
	}
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" && target != "dir" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
			return SkillInstallResult{}, errors.New("cannot resolve home directory; use --target dir --dir <path>")
		}
	}

	var baseDir string
	switch target {
	case "codex":
		baseDir = filepath.Join(home, ".codex", "skills", "aero-android")
	case "claude", "claude-code":
		baseDir = filepath.Join(home, ".claude", "skills", "aero-android")
	case "antigravity":
		baseDir = filepath.Join(home, ".gemini", "antigravity", "skills", "aero-android")
	case "cursor":
		baseDir = filepath.Join(home, ".cursor", "skills", "aero-android")
	case "trae":
		baseDir = filepath.Join(home, ".trae", "skills", "aero-android")
	case "dir":
		if strings.TrimSpace(opts.Dir) == "" {
			return SkillInstallResult{}, errors.New("--dir is required when --target=dir")
		}
		baseDir = filepath.Join(strings.TrimSpace(opts.Dir), "aero-android")
	default:
		return SkillInstallResult{}, fmt.Errorf("unsupported --target %q (expected codex, claude-code, antigravity, cursor, trae, or dir)", target)
	}

	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return SkillInstallResult{}, err
	}
	dest := filepath.Join(baseDir, "SKILL.md")
	if err := os.WriteFile(dest, []byte(DefaultSkillMarkdown), 0o644); err != nil {
		return SkillInstallResult{}, err
	}
	return SkillInstallResult{Target: target, TargetPath: dest}, nil
}
