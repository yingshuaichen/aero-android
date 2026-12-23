package adb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

const (
	DefaultInstallTimeout   = 90 * time.Second
	defaultAppActionTimeout = 15 * time.Second
	cleanupRemoteTimeout    = 5 * time.Second
)

var (
	activityCompPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.]*/[a-zA-Z0-9_.$]+$`)
	permissionPattern   = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.]*$`)
)

var auxToolActivityKeywords = []string{
	"debug",
	"chucker",
	"leakcanary",
	"config",
	"log",
	"devtools",
}

var primaryLauncherKeywords = []string{
	"main",
	"launcher",
	"splash",
	"home",
	"entry",
	"welcome",
	"start",
	"index",
}

// ValidatePackageName enforces a strict Android Java/Kotlin package identifier format and rejects any shell metacharacters.
func ValidatePackageName(pkg string) error {
	if err := protocol.ValidatePackageName(pkg); err != nil {
		return fmt.Errorf("adb: %w", err)
	}
	return nil
}

// ListPackages queries installed packages (`pm list packages -3`, plus `-s` when includeSystem is true)
// and active processes (`ps -A -o NAME` with fallback to `ps`) concurrently in < 3s.
// Results are sorted: third-party apps first, then running apps, then alphabetically.
func (c *Client) ListPackages(ctx context.Context, serial string, includeSystem bool) ([]protocol.AppPackageInfo, error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return nil, errors.New("adb list packages: device serial must not be empty")
	}

	var (
		wg          sync.WaitGroup
		thirdOut    string
		thirdErr    error
		sysOut      string
		sysErr      error
		runningPkgs map[string]struct{}
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		thirdOut, thirdErr = c.ShellCommand(ctx, serial, "pm list packages -3")
	}()
	go func() {
		defer wg.Done()
		runningPkgs = c.queryRunningPackages(ctx, serial)
	}()

	if includeSystem {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sysOut, sysErr = c.ShellCommand(ctx, serial, "pm list packages -s")
		}()
	}

	wg.Wait()

	if thirdErr != nil {
		return nil, fmt.Errorf("adb list third-party packages on %s: %w", serial, thirdErr)
	}
	if includeSystem && sysErr != nil {
		return nil, fmt.Errorf("adb list system packages on %s: %w", serial, sysErr)
	}

	thirdList := parsePackageLines(thirdOut)
	seen := make(map[string]bool, len(thirdList))
	apps := make([]protocol.AppPackageInfo, 0, len(thirdList))

	for _, pkg := range thirdList {
		if seen[pkg] {
			continue
		}
		seen[pkg] = true
		_, running := runningPkgs[pkg]
		apps = append(apps, protocol.AppPackageInfo{
			PackageName: pkg,
			IsSystem:    false,
			IsRunning:   running,
		})
	}

	if includeSystem {
		for _, pkg := range parsePackageLines(sysOut) {
			if seen[pkg] {
				continue
			}
			seen[pkg] = true
			_, running := runningPkgs[pkg]
			apps = append(apps, protocol.AppPackageInfo{
				PackageName: pkg,
				IsSystem:    true,
				IsRunning:   running,
			})
		}
	}

	sort.Slice(apps, func(i, j int) bool {
		if apps[i].IsSystem != apps[j].IsSystem {
			return !apps[i].IsSystem
		}
		if apps[i].IsRunning != apps[j].IsRunning {
			return apps[i].IsRunning
		}
		return apps[i].PackageName < apps[j].PackageName
	})

	return apps, nil
}

type androidAppMetaEntry struct {
	appName     string
	versionName string
	iconBase64  string
}

var (
	androidAppMetaCacheMu sync.RWMutex
	androidAppMetaCache   = make(map[string]androidAppMetaEntry)
)

const remoteAppMetaAPKPath = "/data/local/tmp/aerotest-meta.apk"

// InvalidateAppMetaCache clears cached Android app labels/icons for serial (called after install/uninstall).
func InvalidateAppMetaCache(serial string) {
	prefix := strings.TrimSpace(serial) + "\x00"
	androidAppMetaCacheMu.Lock()
	for k := range androidAppMetaCache {
		if strings.HasPrefix(k, prefix) {
			delete(androidAppMetaCache, k)
		}
	}
	androidAppMetaCacheMu.Unlock()
}

// EnrichPackagesMetadata populates AppName, VersionName, and 48x48 PNG IconBase64 for Android apps
// using AeroTest's self-authored 16 KB AppMetaDumper helper via `app_process`, with in-memory caching.
func (c *Client) EnrichPackagesMetadata(ctx context.Context, serial, localHelperAPK string, includeSystem bool, apps []protocol.AppPackageInfo) {
	serial = strings.TrimSpace(serial)
	if serial == "" || len(apps) == 0 || strings.TrimSpace(localHelperAPK) == "" {
		return
	}

	// Fast path: fill from in-memory cache and detect if any user/listed app is missing metadata.
	needFetch := false
	androidAppMetaCacheMu.RLock()
	for i := range apps {
		if entry, ok := androidAppMetaCache[serial+"\x00"+apps[i].PackageName]; ok {
			if entry.appName != "" {
				apps[i].AppName = entry.appName
			}
			if entry.versionName != "" {
				apps[i].VersionName = entry.versionName
			}
			if entry.iconBase64 != "" {
				apps[i].IconBase64 = entry.iconBase64
			}
		} else {
			needFetch = true
		}
	}
	androidAppMetaCacheMu.RUnlock()

	if !needFetch {
		return
	}

	eCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	// Ensure helper APK exists in /data/local/tmp as read-only 0444 (Android 14+ Safer DCL compliant).
	_, _ = c.ShellCommandWithTimeout(eCtx, serial, "rm -f "+remoteAppMetaAPKPath, 1500*time.Millisecond)
	if err := c.PushFile(eCtx, serial, localHelperAPK, remoteAppMetaAPKPath, 0o444); err != nil {
		return
	}

	modeArg := "user"
	if includeSystem {
		modeArg = "all"
	}
	out, err := c.ShellCommandWithTimeout(eCtx, serial, "CLASSPATH="+remoteAppMetaAPKPath+" app_process / dev.aerotest.ime.AppMetaDumper "+modeArg, 8*time.Second)
	if err != nil || strings.TrimSpace(out) == "" {
		return
	}

	parsed := make(map[string]androidAppMetaEntry, len(apps))
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.Contains(line, "\t") {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		pkg := strings.TrimSpace(parts[0])
		if pkg == "" {
			continue
		}
		var entry androidAppMetaEntry
		if len(parts) > 1 {
			entry.appName = strings.TrimSpace(parts[1])
		}
		if len(parts) > 2 {
			entry.versionName = strings.TrimSpace(parts[2])
		}
		if len(parts) > 3 {
			b64 := strings.TrimSpace(parts[3])
			if len(b64) > 16 {
				entry.iconBase64 = "data:image/png;base64," + b64
			}
		}
		parsed[pkg] = entry
	}
	if len(parsed) == 0 {
		return
	}

	androidAppMetaCacheMu.Lock()
	if len(androidAppMetaCache) > 3000 {
		androidAppMetaCache = make(map[string]androidAppMetaEntry)
	}
	for pkg, entry := range parsed {
		androidAppMetaCache[serial+"\x00"+pkg] = entry
	}
	androidAppMetaCacheMu.Unlock()

	for i := range apps {
		if entry, ok := parsed[apps[i].PackageName]; ok {
			if entry.appName != "" {
				apps[i].AppName = entry.appName
			}
			if entry.versionName != "" {
				apps[i].VersionName = entry.versionName
			}
			if entry.iconBase64 != "" {
				apps[i].IconBase64 = entry.iconBase64
			}
		}
	}
}

func (c *Client) queryRunningPackages(ctx context.Context, serial string) map[string]struct{} {
	out, err := c.ShellCommand(ctx, serial, "ps -A -o NAME")
	if err == nil {
		if parsed, ok := parsePSNamesOutput(out); ok {
			return parsed
		}
	}

	fallbackOut, fbErr := c.ShellCommand(ctx, serial, "ps")
	if fbErr != nil {
		return map[string]struct{}{}
	}
	return parseLegacyPSOutput(fallbackOut)
}

func parsePackageLines(out string) []string {
	var pkgs []string
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "package:") {
			continue
		}
		pkg := strings.TrimSpace(strings.TrimPrefix(line, "package:"))
		if pkg != "" {
			pkgs = append(pkgs, pkg)
		}
	}
	return pkgs
}

func parsePSNamesOutput(out string) (map[string]struct{}, bool) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil, false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "ps:") || strings.Contains(lower, "bad -") || strings.Contains(lower, "unknown option") || strings.Contains(lower, "invalid option") {
		return nil, false
	}

	running := make(map[string]struct{})
	validLines := 0
	for _, rawLine := range strings.Split(trimmed, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.EqualFold(line, "NAME") {
			continue
		}
		// If columns exist (unexpected full ps format), pick the last whitespace token.
		fields := strings.Fields(line)
		name := fields[len(fields)-1]
		validLines++
		recordRunningProcess(running, name)
	}
	if validLines == 0 {
		return nil, false
	}
	return running, true
}

func parseLegacyPSOutput(out string) map[string]struct{} {
	running := make(map[string]struct{})
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		last := fields[len(fields)-1]
		if strings.EqualFold(last, "NAME") {
			continue
		}
		recordRunningProcess(running, last)
	}
	return running
}

func recordRunningProcess(set map[string]struct{}, procName string) {
	procName = strings.TrimSpace(procName)
	if procName == "" || strings.HasPrefix(procName, "[") {
		return
	}
	set[procName] = struct{}{}
	if base, _, hasColon := strings.Cut(procName, ":"); hasColon && base != "" {
		set[base] = struct{}{}
	}
}

// InstallAPK pushes localAPKPath to `/data/local/tmp/aerotest-install-<rand>.apk`, executes
// `pm install -r -t`, checks for `"Success"`, and unconditionally deletes the temporary APK in defer.
func (c *Client) InstallAPK(ctx context.Context, serial string, localAPKPath string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb install apk: device serial must not be empty")
	}
	localAPKPath = strings.TrimSpace(localAPKPath)
	if localAPKPath == "" {
		return errors.New("adb install apk: localAPKPath must not be empty")
	}

	installCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		installCtx, cancel = context.WithTimeout(ctx, DefaultInstallTimeout)
		defer cancel()
	}

	randSuffix, err := randomTempHex(8)
	if err != nil {
		return fmt.Errorf("adb install apk: generate temp id: %w", err)
	}
	remotePath := "/data/local/tmp/aerotest-install-" + randSuffix + ".apk"

	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), cleanupRemoteTimeout)
		defer cleanCancel()
		_, _ = c.ShellCommandWithTimeout(cleanCtx, serial, "rm -f "+remotePath, cleanupRemoteTimeout)
	}()

	if err := c.PushFile(installCtx, serial, localAPKPath, remotePath, 0o644); err != nil {
		return fmt.Errorf("adb install apk push on %s: %w", serial, err)
	}

	pmTimeout := DefaultInstallTimeout
	if dl, ok := installCtx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return fmt.Errorf("adb install apk on %s: %w", serial, context.DeadlineExceeded)
		}
		pmTimeout = rem
	}

	out, err := c.ShellCommandWithTimeout(installCtx, serial, "pm install -r -t -g "+remotePath, pmTimeout)
	if err != nil {
		return fmt.Errorf("adb install apk on %s: %w", serial, err)
	}
	if !strings.Contains(out, "Success") && isUnsupportedGrantOptionOutput(out) {
		if dl, ok := installCtx.Deadline(); ok {
			rem := time.Until(dl)
			if rem <= 0 {
				return fmt.Errorf("adb install apk on %s: %w", serial, context.DeadlineExceeded)
			}
			pmTimeout = rem
		}
		out, err = c.ShellCommandWithTimeout(installCtx, serial, "pm install -r -t "+remotePath, pmTimeout)
		if err != nil {
			return fmt.Errorf("adb install apk on %s: %w", serial, err)
		}
	}
	if !strings.Contains(out, "Success") {
		return FormatInstallAPKError(serial, out)
	}
	InvalidateAppMetaCache(serial)
	return nil
}

func isUnsupportedGrantOptionOutput(out string) bool {
	lower := strings.ToLower(strings.TrimSpace(out))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "unknown option") ||
		strings.Contains(lower, "invalid option") ||
		strings.Contains(lower, "illegal option") ||
		strings.Contains(lower, "unrecognized option") ||
		strings.Contains(lower, "bad option") ||
		strings.Contains(lower, "usage: pm install") ||
		(strings.Contains(lower, "-g") && (strings.Contains(lower, "error") || strings.Contains(lower, "usage") || strings.Contains(lower, "not supported")))
}

// GrantPermission validates pkg and permission and runs `pm grant <pkg> <permission>`.
func (c *Client) GrantPermission(ctx context.Context, serial, pkg, permission string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb grant permission: device serial must not be empty")
	}
	if err := ValidatePackageName(pkg); err != nil {
		return err
	}
	permission = strings.TrimSpace(permission)
	if permission == "" || !permissionPattern.MatchString(permission) {
		return fmt.Errorf("adb grant permission: invalid permission %q", permission)
	}

	out, err := c.ShellCommandWithTimeout(ctx, serial, fmt.Sprintf("pm grant %s %s", pkg, permission), defaultAppActionTimeout)
	if err != nil {
		return fmt.Errorf("adb pm grant %s %s on %s: %w", pkg, permission, serial, err)
	}
	lower := strings.ToLower(strings.TrimSpace(out))
	if strings.Contains(lower, "exception") ||
		strings.Contains(lower, "unknown permission") ||
		strings.Contains(lower, "error:") ||
		strings.Contains(lower, "not a changeable permission") ||
		strings.Contains(lower, "failure") {
		return fmt.Errorf("adb pm grant %s %s on %s failed: %s", pkg, permission, serial, strings.TrimSpace(out))
	}
	return nil
}

// FormatInstallAPKError enriches raw `pm install` failure output with clear human-readable Chinese guidance
// for OEM USB-install interceptions on Xiaomi MIUI/HyperOS, OPPO ColorOS, Vivo OriginOS, and Huawei EMUI.
func FormatInstallAPKError(serial, rawOutput string) error {
	detail := strings.TrimSpace(rawOutput)
	if detail == "" {
		detail = "INSTALL_FAILED_UNKNOWN (no Success marker)"
	}
	lower := strings.ToLower(detail)

	switch {
	case strings.Contains(lower, "install_failed_version_downgrade"):
		return fmt.Errorf("adb install apk on %s failed: %s（提示：版本降级冲突，设备上已安装更高版本的应用，请先卸载旧版后再重新安装）", serial, detail)

	case strings.Contains(lower, "install_failed_update_incompatible"):
		return fmt.Errorf("adb install apk on %s failed: %s（提示：应用签名不一致，当前 APK 与设备已安装版本的签名冲突，请先卸载旧版后再重新安装）", serial, detail)

	case strings.Contains(lower, "install_failed_insufficient_storage"):
		return fmt.Errorf("adb install apk on %s failed: %s（提示：设备存储空间不足，请清理手机存储空间后重试安装）", serial, detail)

	case strings.Contains(lower, "install_failed_user_restricted") ||
		strings.Contains(lower, "install canceled by user") ||
		strings.Contains(lower, "miui") ||
		strings.Contains(lower, "hyperos"):
		return fmt.Errorf("adb install apk on %s failed: %s（提示：小米 MIUI/HyperOS 已拦截 USB 安装，请在手机「设置 → 开发者选项」中开启「USB 安装」与「USB 调试（安全设置）」，并在手机弹窗确认授权）", serial, detail)

	case strings.Contains(lower, "coloros") ||
		strings.Contains(lower, "oplus") ||
		strings.Contains(lower, "install_failed_aborted"):
		return fmt.Errorf("adb install apk on %s failed: %s（提示：OPPO ColorOS / 一加设备已拦截 USB 安装，请在手机「设置 → 开发者选项」中开启「禁止权限监控」与「通过 USB 安装应用」）", serial, detail)

	case strings.Contains(lower, "vivo") ||
		strings.Contains(lower, "originos") ||
		strings.Contains(lower, "install_failed_verification_failure"):
		return fmt.Errorf("adb install apk on %s failed: %s（提示：Vivo / iQOO OriginOS 拦截了 ADB 装包，请在手机屏幕输入密码确认，或在「开发者选项」中关闭「监控 ADB 安装应用」）", serial, detail)

	case strings.Contains(lower, "huawei") ||
		strings.Contains(lower, "emui") ||
		strings.Contains(lower, "install_failed_blocked") ||
		strings.Contains(lower, "install_failed_verification_timeout"):
		return fmt.Errorf("adb install apk on %s failed: %s（提示：华为 EMUI / 荣耀设备已拦截 ADB 安装，请在手机「设置 → 系统和更新 → 开发人员选项」中关闭「监控 ADB 安装应用」并开启「仅充电模式下允许 ADB 调试」）", serial, detail)

	default:
		return fmt.Errorf("adb install apk on %s failed: %s", serial, detail)
	}
}

// UninstallPackage validates pkg and runs `pm uninstall <pkg>`.
func (c *Client) UninstallPackage(ctx context.Context, serial string, pkg string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb uninstall: device serial must not be empty")
	}
	if err := ValidatePackageName(pkg); err != nil {
		return err
	}

	out, err := c.ShellCommandWithTimeout(ctx, serial, "pm uninstall "+pkg, defaultAppActionTimeout)
	if err != nil {
		return fmt.Errorf("adb uninstall %s on %s: %w", pkg, serial, err)
	}
	if !strings.Contains(out, "Success") {
		detail := strings.TrimSpace(out)
		if detail == "" {
			detail = "DELETE_FAILED_UNKNOWN"
		}
		return fmt.Errorf("adb uninstall %s on %s failed: %s", pkg, serial, detail)
	}
	InvalidateAppMetaCache(serial)
	return nil
}

// LaunchPackage launches either an explicit `pkg/Activity` component (after strict validation)
// or a package name by resolving its primary LAUNCHER activity (scoring candidates from
// `dumpsys package <pkg>` to avoid auxiliary debug/chucker/leakcanary entries), with `monkey` fallback.
func (c *Client) LaunchPackage(ctx context.Context, serial string, pkg string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb launch: device serial must not be empty")
	}
	pkg = strings.TrimSpace(pkg)
	if strings.Contains(pkg, "/") {
		if err := validateActivityComponent(pkg); err != nil {
			return err
		}
		startOut, startErr := c.ShellCommandWithTimeout(ctx, serial, "am start -W -n '"+pkg+"'", defaultAppActionTimeout)
		if startErr != nil {
			return fmt.Errorf("adb launch %s on %s: %w", pkg, serial, startErr)
		}
		if hasAMStartFailure(startOut) {
			return fmt.Errorf("adb launch %s on %s failed: %s", pkg, serial, strings.TrimSpace(startOut))
		}
		return nil
	}
	if err := ValidatePackageName(pkg); err != nil {
		return err
	}

	var resolvedComp string
	resolveCmd := "cmd package resolve-activity --brief -c android.intent.category.LAUNCHER " + pkg
	if resolveOut, err := c.ShellCommandWithTimeout(ctx, serial, resolveCmd, defaultAppActionTimeout); err == nil {
		resolvedComp = extractResolvedActivityComponent(resolveOut)
	}

	if resolvedComp == "" || isAuxToolActivity(resolvedComp) {
		if dumpOut, dumpErr := c.ShellCommandWithTimeout(ctx, serial, "dumpsys package "+pkg, defaultAppActionTimeout); dumpErr == nil {
			if primary := SelectPrimaryLauncherActivity(dumpOut, pkg); primary != "" {
				if resolvedComp == "" || scoreLauncherActivity(primary, pkg) > scoreLauncherActivity(resolvedComp, pkg) {
					startOut, startErr := c.ShellCommandWithTimeout(ctx, serial, "am start -W -n '"+primary+"'", defaultAppActionTimeout)
					if startErr == nil && !hasAMStartFailure(startOut) {
						return nil
					}
				}
			}
		}
	}

	if resolvedComp != "" {
		startOut, startErr := c.ShellCommandWithTimeout(ctx, serial, "am start -W -n '"+resolvedComp+"'", defaultAppActionTimeout)
		if startErr == nil && !hasAMStartFailure(startOut) {
			return nil
		}
	}

	monkeyCmd := fmt.Sprintf("monkey -p %s -c android.intent.category.LAUNCHER 1", pkg)
	monkeyOut, err := c.ShellCommandWithTimeout(ctx, serial, monkeyCmd, defaultAppActionTimeout)
	if err != nil {
		return fmt.Errorf("adb launch %s on %s: %w", pkg, serial, err)
	}
	lower := strings.ToLower(monkeyOut)
	if strings.Contains(lower, "no activities found") || strings.Contains(lower, "monkey aborted") {
		return fmt.Errorf("adb launch %s on %s failed: %s", pkg, serial, strings.TrimSpace(monkeyOut))
	}
	return nil
}

func validateActivityComponent(comp string) error {
	if comp == "" || strings.ContainsAny(comp, " \t\r\n'\"`;|&") || !activityCompPattern.MatchString(comp) {
		return fmt.Errorf("adb: invalid activity component %q", comp)
	}
	pkgPart, _, ok := strings.Cut(comp, "/")
	if !ok {
		return fmt.Errorf("adb: invalid activity component %q", comp)
	}
	return ValidatePackageName(pkgPart)
}

// SelectPrimaryLauncherActivity parses `dumpsys package <pkg>` output for components matching
// `android.intent.action.MAIN` + `android.intent.category.LAUNCHER` and returns the highest-scored
// primary business launcher activity, downranking auxiliary debug/chucker/leakcanary/config/log/devtools
// entries and preferring components matching the package prefix.
func SelectPrimaryLauncherActivity(dumpsysOutput, pkg string) string {
	pkg = strings.TrimSpace(pkg)
	if strings.TrimSpace(dumpsysOutput) == "" || pkg == "" {
		return ""
	}

	candidates := extractMainLauncherCandidates(dumpsysOutput, pkg)
	if len(candidates) == 0 {
		return ""
	}

	best := candidates[0]
	bestScore := scoreLauncherActivity(best, pkg)
	for _, cand := range candidates[1:] {
		sc := scoreLauncherActivity(cand, pkg)
		if sc > bestScore {
			best = cand
			bestScore = sc
		}
	}
	return best
}

func extractMainLauncherCandidates(dumpsysOutput, pkg string) []string {
	lines := strings.Split(dumpsysOutput, "\n")
	var (
		inMainSection bool
		mainIndent    int
		curComp       string
		curIndent     int
		curHasLaunch  bool
		seen          = make(map[string]struct{})
		candidates    []string
	)

	flushEntry := func() {
		if curComp != "" && curHasLaunch {
			if _, dup := seen[curComp]; !dup {
				seen[curComp] = struct{}{}
				candidates = append(candidates, curComp)
			}
		}
		curComp = ""
		curHasLaunch = false
	}

	pkgPrefix := pkg + "/"
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			if inMainSection {
				flushEntry()
				inMainSection = false
			}
			continue
		}
		indent := len(rawLine) - len(strings.TrimLeft(rawLine, " \t"))

		if trimmed == "android.intent.action.MAIN:" {
			flushEntry()
			inMainSection = true
			mainIndent = indent
			continue
		}
		if !inMainSection {
			continue
		}
		if indent <= mainIndent {
			flushEntry()
			inMainSection = false
			continue
		}

		// Detect component header line like `a1b2c3d com.example.app/.MainActivity filter 1234567`
		if comp := findComponentToken(trimmed, pkgPrefix); comp != "" {
			flushEntry()
			curComp = comp
			curIndent = indent
			if strings.Contains(trimmed, "android.intent.category.LAUNCHER") {
				curHasLaunch = true
			}
			continue
		}

		if curComp != "" && indent >= curIndent {
			if strings.Contains(trimmed, "android.intent.category.LAUNCHER") {
				curHasLaunch = true
			}
		}
	}
	flushEntry()
	return candidates
}

func findComponentToken(line, pkgPrefix string) string {
	for _, tok := range strings.Fields(line) {
		clean := strings.Trim(tok, ",;(){}'\"")
		if strings.HasPrefix(clean, pkgPrefix) && activityCompPattern.MatchString(clean) {
			return clean
		}
	}
	return ""
}

func isAuxToolActivity(comp string) bool {
	lower := strings.ToLower(comp)
	_, act, hasSlash := strings.Cut(lower, "/")
	target := lower
	if hasSlash {
		target = act
	}
	for _, kw := range auxToolActivityKeywords {
		if strings.Contains(target, kw) {
			return true
		}
	}
	return false
}

func scoreLauncherActivity(comp, pkg string) int {
	score := 100
	_, act, hasSlash := strings.Cut(comp, "/")
	if !hasSlash {
		act = comp
	}
	lowerAct := strings.ToLower(act)
	lowerPkg := strings.ToLower(pkg)

	auxHit := false
	for _, kw := range auxToolActivityKeywords {
		if strings.Contains(lowerAct, kw) {
			score -= 100
			auxHit = true
		}
	}

	// Prefer activities declared under the app's own package prefix (relative `.Foo` or `pkg.Foo`).
	if strings.HasPrefix(act, ".") || strings.HasPrefix(lowerAct, lowerPkg+".") {
		score += 40
	}

	if !auxHit {
		simpleName := lowerAct
		if dot := strings.LastIndexByte(simpleName, '.'); dot >= 0 {
			simpleName = simpleName[dot+1:]
		}
		for _, kw := range primaryLauncherKeywords {
			if strings.Contains(simpleName, kw) {
				if kw == "main" || kw == "launcher" || kw == "splash" {
					score += 25
				} else {
					score += 15
				}
				break
			}
		}
	}

	return score
}

// ForceStopPackage validates pkg and executes `am force-stop <pkg>`.
func (c *Client) ForceStopPackage(ctx context.Context, serial string, pkg string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb force-stop: device serial must not be empty")
	}
	if err := ValidatePackageName(pkg); err != nil {
		return err
	}
	_, err := c.ShellCommandWithTimeout(ctx, serial, "am force-stop "+pkg, defaultAppActionTimeout)
	if err != nil {
		return fmt.Errorf("adb force-stop %s on %s: %w", pkg, serial, err)
	}
	return nil
}

// ClearPackageData validates pkg and executes `pm clear <pkg>`.
func (c *Client) ClearPackageData(ctx context.Context, serial string, pkg string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb clear data: device serial must not be empty")
	}
	if err := ValidatePackageName(pkg); err != nil {
		return err
	}
	out, err := c.ShellCommandWithTimeout(ctx, serial, "pm clear "+pkg, defaultAppActionTimeout)
	if err != nil {
		return fmt.Errorf("adb pm clear %s on %s: %w", pkg, serial, err)
	}
	if !strings.Contains(strings.ToLower(out), "success") {
		detail := strings.TrimSpace(out)
		if detail == "" {
			detail = "CLEAR_FAILED_UNKNOWN (no Success marker)"
		}
		return fmt.Errorf("adb pm clear %s on %s failed: %s", pkg, serial, detail)
	}
	return nil
}

func extractResolvedActivityComponent(out string) string {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.Contains(line, "=") || strings.Contains(line, " ") {
			continue
		}
		if activityCompPattern.MatchString(line) {
			return line
		}
	}
	return ""
}

func hasAMStartFailure(out string) bool {
	lower := strings.ToLower(out)
	return strings.Contains(lower, "error:") ||
		strings.Contains(lower, "error type") ||
		strings.Contains(lower, "exception") ||
		strings.Contains(lower, "unable to resolve")
}

func randomTempHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
