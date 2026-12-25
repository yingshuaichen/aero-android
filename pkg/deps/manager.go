package deps

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// EmbeddedScrcpyServerSHA256 pins the official Apache-2.0 Genymobile scrcpy-server v2.7 digest.
// EmbeddedAeroTestIMESHA256 pins AeroTest's self-authored lightweight Android IME & clipboard APK.
const (
	EmbeddedScrcpyServerVersion = "v2.7"
	EmbeddedScrcpyServerSHA256  = "a23c5659f36c260f105c022d27bcb3eafffa26070e7baa9eda66d01377a1adba"
	EmbeddedAeroTestIMEVersion  = "v0.5.1"
	EmbeddedAeroTestIMESHA256   = "10d0544ea7de279bf8a7a89dbc2c8b53b2ea50fe5f17bac429d0f5a793ecb59e"
	EmbeddedAeroU2Version       = "v0.3.0"
	EmbeddedAeroU2SHA256        = "0525aba2b5a7b154537580d412cf4b31be6c38bcb0f78c790825173455abb9c4"
	DefaultMirrorBaseURL        = "https://dl.google.com/android/repository"
	DefaultDownloadTimeout      = 2 * time.Minute

	maxPlatformToolsZipBytes   = 256 << 20 // 256 MiB safety cap
	maxExtractedBinarySizeByte = 128 << 20 // 128 MiB per extracted binary safety cap
)

//go:embed assets/scrcpy-server-v2.7.jar
var embeddedScrcpyServer []byte

//go:embed assets/aerotest-ime.apk
var embeddedAeroTestIME []byte

//go:embed assets/aero-u2.dex
var embeddedAeroU2Dex []byte

// Config customizes dependency lookup and download behavior.
type Config struct {
	HomeDir         string
	HTTPClient      *http.Client
	GOOS            string
	LookPath        func(file string) (string, error)
	DownloadTimeout time.Duration
}

// Manager locates and provisions scrcpy-server and adb without touching existing host processes.
type Manager struct {
	cfg Config
	mu  sync.Mutex
}

// NewManager creates a zero-config dependency manager using standard environment defaults.
func NewManager() *Manager {
	return &Manager{}
}

// NewManagerWithConfig creates a dependency manager with explicit configuration overrides.
func NewManagerWithConfig(cfg Config) *Manager {
	return &Manager{cfg: cfg}
}

// firstNonEmptyEnv returns the first non-empty trimmed environment variable among keys.
func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// HomeDir resolves the runtime directory (`AERO_ANDROID_HOME`, fallback `AEROTEST_HOME`, or `~/.aerotest`).
func (m *Manager) HomeDir() (string, error) {
	if explicit := strings.TrimSpace(m.cfg.HomeDir); explicit != "" {
		return explicit, nil
	}
	if envHome := firstNonEmptyEnv("AERO_ANDROID_HOME", "AEROTEST_HOME"); envHome != "" {
		return envHome, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("deps: resolve user home directory: %w", err)
	}
	return filepath.Join(userHome, ".aerotest"), nil
}

// ResolveScrcpyServer locates scrcpy-server.jar in priority order:
//  1. AERO_ANDROID_SCRCPY_SERVER_PATH / AEROTEST_SCRCPY_SERVER_PATH (if set and regular file exists)
//  2. <homeDir>/plugins/scrcpy-server.jar (hot-update override slot)
//  3. <homeDir>/cache/scrcpy-server-v2.7.jar (extracted from embedded v2.7 & SHA-256 verified)
func (m *Manager) ResolveScrcpyServer() (string, error) {
	for _, envKey := range []string{"AERO_ANDROID_SCRCPY_SERVER_PATH", "AEROTEST_SCRCPY_SERVER_PATH"} {
		if envPath := strings.TrimSpace(os.Getenv(envKey)); envPath != "" {
			if isRegularFile(envPath) {
				return envPath, nil
			}
		}
	}

	homeDir, err := m.HomeDir()
	if err != nil {
		return "", err
	}

	pluginPath := filepath.Join(homeDir, "plugins", "scrcpy-server.jar")
	if isRegularFile(pluginPath) {
		return pluginPath, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	cacheDir := filepath.Join(homeDir, "cache")
	cachePath := filepath.Join(cacheDir, "scrcpy-server-v2.7.jar")
	if fileMatchesSHA256(cachePath, EmbeddedScrcpyServerSHA256) {
		return cachePath, nil
	}

	sum := sha256.Sum256(embeddedScrcpyServer)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, EmbeddedScrcpyServerSHA256) {
		return "", fmt.Errorf("deps: embedded scrcpy-server sha256 mismatch: got %s, want %s", got, EmbeddedScrcpyServerSHA256)
	}

	if err := writeBytesAtomic(cachePath, embeddedScrcpyServer, 0o644); err != nil {
		return "", fmt.Errorf("deps: extract embedded scrcpy-server: %w", err)
	}
	if !fileMatchesSHA256(cachePath, EmbeddedScrcpyServerSHA256) {
		return "", errors.New("deps: extracted scrcpy-server failed post-write sha256 verification")
	}
	return cachePath, nil
}

// ResolveAeroTestIME extracts and SHA-256 verifies AeroTest's self-authored lightweight Android IME APK
// into `<homeDir>/cache/aerotest-ime-v0.5.1.apk` (with optional AERO_ANDROID_IME_APK_PATH / AEROTEST_IME_APK_PATH override).
func (m *Manager) ResolveAeroTestIME() (string, error) {
	for _, envKey := range []string{"AERO_ANDROID_IME_APK_PATH", "AEROTEST_IME_APK_PATH"} {
		if envPath := strings.TrimSpace(os.Getenv(envKey)); envPath != "" {
			if isRegularFile(envPath) {
				return envPath, nil
			}
		}
	}

	homeDir, err := m.HomeDir()
	if err != nil {
		return "", err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	cachePath := filepath.Join(homeDir, "cache", "aerotest-ime-"+EmbeddedAeroTestIMEVersion+".apk")
	if fileMatchesSHA256(cachePath, EmbeddedAeroTestIMESHA256) {
		return cachePath, nil
	}

	sum := sha256.Sum256(embeddedAeroTestIME)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, EmbeddedAeroTestIMESHA256) {
		return "", fmt.Errorf("deps: embedded aerotest-ime.apk sha256 mismatch: got %s, want %s", got, EmbeddedAeroTestIMESHA256)
	}

	if err := writeBytesAtomic(cachePath, embeddedAeroTestIME, 0o644); err != nil {
		return "", fmt.Errorf("deps: extract embedded aerotest-ime.apk: %w", err)
	}
	if !fileMatchesSHA256(cachePath, EmbeddedAeroTestIMESHA256) {
		return "", errors.New("deps: extracted aerotest-ime.apk failed post-write sha256 verification")
	}
	return cachePath, nil
}

// ResolveAeroU2Dex extracts and SHA-256 verifies the embedded zero-install resident `aero-u2.dex`
// agent (< 15 KB) into `<homeDir>/cache/aero-u2-v0.3.0.dex` (with optional `AERO_ANDROID_U2_DEX_PATH` / `AEROTEST_U2_DEX_PATH` override).
func (m *Manager) ResolveAeroU2Dex() (string, error) {
	for _, envKey := range []string{"AERO_ANDROID_U2_DEX_PATH", "AEROTEST_U2_DEX_PATH"} {
		if envPath := strings.TrimSpace(os.Getenv(envKey)); envPath != "" {
			if isRegularFile(envPath) {
				return envPath, nil
			}
		}
	}

	homeDir, err := m.HomeDir()
	if err != nil {
		return "", err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	cachePath := filepath.Join(homeDir, "cache", "aero-u2-"+EmbeddedAeroU2Version+".dex")
	if fileMatchesSHA256(cachePath, EmbeddedAeroU2SHA256) {
		return cachePath, nil
	}

	sum := sha256.Sum256(embeddedAeroU2Dex)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, EmbeddedAeroU2SHA256) {
		return "", fmt.Errorf("deps: embedded aero-u2.dex sha256 mismatch: got %s, want %s", got, EmbeddedAeroU2SHA256)
	}

	if err := writeBytesAtomic(cachePath, embeddedAeroU2Dex, 0o644); err != nil {
		return "", fmt.Errorf("deps: extract embedded aero-u2.dex: %w", err)
	}
	if !fileMatchesSHA256(cachePath, EmbeddedAeroU2SHA256) {
		return "", errors.New("deps: extracted aero-u2.dex failed post-write sha256 verification")
	}
	return cachePath, nil
}

// ResolveADB locates or provisions the Android Platform Tools `adb` binary in priority order:
//  1. AERO_ANDROID_ADB_PATH / AEROTEST_ADB_PATH (if set and regular file exists)
//  2. <homeDir>/bin/adb (or adb.exe + companion AdbWin*.dll on Windows)
//  3. exec.LookPath("adb")
//  4. On-demand download from AERO_ANDROID_MIRROR_BASE_URL / AEROTEST_MIRROR_BASE_URL (default Google repository)
func (m *Manager) ResolveADB(ctx context.Context) (string, error) {
	for _, envKey := range []string{"AERO_ANDROID_ADB_PATH", "AEROTEST_ADB_PATH"} {
		if envPath := strings.TrimSpace(os.Getenv(envKey)); envPath != "" {
			if isRegularFile(envPath) {
				return envPath, nil
			}
		}
	}

	homeDir, err := m.HomeDir()
	if err != nil {
		return "", err
	}

	goos := m.goos()
	binDir := filepath.Join(homeDir, "bin")
	if localBin, ok := hasAllLocalADBFiles(binDir, goos); ok {
		return localBin, nil
	}

	lookPath := m.cfg.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if sysADB, err := lookPath("adb"); err == nil && sysADB != "" && isRegularFile(sysADB) {
		return sysADB, nil
	}

	// Only probe well-known host SDK locations in normal runtime (skip when tests inject custom LookPath or HTTPClient).
	if m.cfg.LookPath == nil && m.cfg.HTTPClient == nil {
		adbName := "adb"
		if goos == "windows" {
			adbName = "adb.exe"
		}
		var sdkCandidates []string
		for _, sdkEnv := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
			if root := strings.TrimSpace(os.Getenv(sdkEnv)); root != "" {
				sdkCandidates = append(sdkCandidates, filepath.Join(root, "platform-tools", adbName))
			}
		}
		if userHome, hErr := os.UserHomeDir(); hErr == nil && userHome != "" {
			switch goos {
			case "darwin":
				sdkCandidates = append(sdkCandidates,
					filepath.Join(userHome, "Library", "Android", "sdk", "platform-tools", adbName),
					"/opt/homebrew/bin/adb",
					"/opt/homebrew/share/android-commandlinetools/platform-tools/adb",
					"/usr/local/bin/adb",
				)
			case "linux":
				sdkCandidates = append(sdkCandidates,
					filepath.Join(userHome, "Android", "Sdk", "platform-tools", adbName),
					"/usr/bin/adb",
					"/usr/local/bin/adb",
				)
			case "windows":
				if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
					sdkCandidates = append(sdkCandidates, filepath.Join(localAppData, "Android", "Sdk", "platform-tools", adbName))
				}
			}
		}
		for _, cand := range sdkCandidates {
			if isRegularFile(cand) {
				return cand, nil
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if localBin, ok := hasAllLocalADBFiles(binDir, goos); ok {
		return localBin, nil
	}

	if err := m.downloadAndExtractADB(ctx, homeDir, binDir, goos); err != nil {
		return "", err
	}
	localBin, ok := hasAllLocalADBFiles(binDir, goos)
	if !ok {
		return "", fmt.Errorf("deps: extracted adb binary or companion files missing at %s", localBin)
	}
	return localBin, nil
}

func (m *Manager) goos() string {
	if explicit := strings.TrimSpace(m.cfg.GOOS); explicit != "" {
		return explicit
	}
	return runtime.GOOS
}

func (m *Manager) httpClient() *http.Client {
	if m.cfg.HTTPClient != nil {
		return m.cfg.HTTPClient
	}
	return http.DefaultClient
}

func (m *Manager) downloadTimeout() time.Duration {
	if m.cfg.DownloadTimeout > 0 {
		return m.cfg.DownloadTimeout
	}
	return DefaultDownloadTimeout
}

func (m *Manager) downloadAndExtractADB(ctx context.Context, homeDir, binDir, goos string) error {
	orderedSpecs, err := platformToolsFilesForOS(goos)
	if err != nil {
		return err
	}

	baseURL := strings.TrimRight(firstNonEmptyEnv("AERO_ANDROID_MIRROR_BASE_URL", "AEROTEST_MIRROR_BASE_URL"), "/")
	if baseURL == "" {
		baseURL = DefaultMirrorBaseURL
	}
	downloadURL := fmt.Sprintf("%s/platform-tools-latest-%s.zip", baseURL, goos)

	dlCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		dlCtx, cancel = context.WithTimeout(ctx, m.downloadTimeout())
		defer cancel()
	}

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("deps: build platform-tools download request: %w", err)
	}

	resp, err := m.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("deps: download platform-tools from %s: %w", downloadURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("deps: download platform-tools from %s returned HTTP %d", downloadURL, resp.StatusCode)
	}

	cacheDir := filepath.Join(homeDir, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return fmt.Errorf("deps: create cache directory: %w", err)
	}

	tmpZip, err := os.CreateTemp(cacheDir, "platform-tools-*.zip.tmp")
	if err != nil {
		return fmt.Errorf("deps: create temp zip file: %w", err)
	}
	tmpZipPath := tmpZip.Name()
	defer func() {
		_ = tmpZip.Close()
		_ = os.Remove(tmpZipPath)
	}()

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxPlatformToolsZipBytes+1)
	written, err := io.Copy(io.MultiWriter(tmpZip, hasher), limited)
	if err != nil {
		return fmt.Errorf("deps: stream platform-tools zip: %w", err)
	}
	if written > maxPlatformToolsZipBytes {
		return fmt.Errorf("deps: platform-tools archive exceeds safety limit (%d bytes)", maxPlatformToolsZipBytes)
	}

	if expectedSHA := strings.ToLower(firstNonEmptyEnv("AERO_ANDROID_ADB_SHA256", "AEROTEST_ADB_SHA256")); expectedSHA != "" {
		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		if actualSHA != expectedSHA {
			return fmt.Errorf("deps: platform-tools sha256 mismatch: got %s, want %s", actualSHA, expectedSHA)
		}
	}

	zr, err := zip.NewReader(tmpZip, written)
	if err != nil {
		return fmt.Errorf("deps: open platform-tools zip archive: %w", err)
	}

	zipEntries := make(map[string]*zip.File, len(zr.File))
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		normalizedName := strings.TrimPrefix(strings.ReplaceAll(zf.Name, "\\", "/"), "./")
		zipEntries[normalizedName] = zf
	}

	for _, spec := range orderedSpecs {
		if filepath.Base(spec.targetBase) != spec.targetBase || strings.Contains(spec.targetBase, "..") {
			return fmt.Errorf("deps: unsafe target filename %q", spec.targetBase)
		}
		if _, exists := zipEntries[spec.zipEntry]; !exists {
			return fmt.Errorf("deps: required entry %q missing from platform-tools archive", spec.zipEntry)
		}
	}

	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return fmt.Errorf("deps: create bin directory: %w", err)
	}

	type stagedFile struct {
		tmpPath string
		dstPath string
	}
	staged := make([]stagedFile, 0, len(orderedSpecs))
	committed := make([]string, 0, len(orderedSpecs))
	cleanupPartial := func() {
		for _, sf := range staged {
			_ = os.Remove(sf.tmpPath)
		}
		for _, dst := range committed {
			_ = os.Remove(dst)
		}
	}

	// Phase 1: Stage and fsync all required entries into temp files first.
	for _, spec := range orderedSpecs {
		zf := zipEntries[spec.zipEntry]
		tmpPath, err := stageZipEntryTemp(zf, binDir, spec.perm)
		if err != nil {
			cleanupPartial()
			return fmt.Errorf("deps: extract %s: %w", spec.zipEntry, err)
		}
		staged = append(staged, stagedFile{
			tmpPath: tmpPath,
			dstPath: filepath.Join(binDir, spec.targetBase),
		})
	}

	// Phase 2: Rename companion DLLs FIRST and atomically rename adb(.exe) LAST.
	for _, sf := range staged {
		if err := os.Rename(sf.tmpPath, sf.dstPath); err != nil {
			exeName, _ := requiredADBFilesForOS(goos)
			_ = os.Remove(filepath.Join(binDir, exeName))
			cleanupPartial()
			return fmt.Errorf("deps: commit extracted file %s: %w", filepath.Base(sf.dstPath), err)
		}
		committed = append(committed, sf.dstPath)
	}

	return nil
}

type platformToolFileSpec struct {
	zipEntry   string
	targetBase string
	perm       os.FileMode
}

func requiredADBFilesForOS(goos string) (exeName string, companions []string) {
	if goos == "windows" {
		return "adb.exe", []string{"AdbWinApi.dll", "AdbWinUsbApi.dll"}
	}
	return "adb", nil
}

func hasAllLocalADBFiles(binDir, goos string) (string, bool) {
	exeName, companions := requiredADBFilesForOS(goos)
	exePath := filepath.Join(binDir, exeName)
	if !isRegularFile(exePath) {
		return exePath, false
	}
	for _, comp := range companions {
		if !isRegularFile(filepath.Join(binDir, comp)) {
			return exePath, false
		}
	}
	return exePath, true
}

// platformToolsFilesForOS returns required archive entries ordered so companion libraries
// are committed BEFORE the primary executable (`adb.exe` / `adb`) is renamed LAST.
func platformToolsFilesForOS(goos string) ([]platformToolFileSpec, error) {
	switch goos {
	case "darwin", "linux":
		return []platformToolFileSpec{
			{zipEntry: "platform-tools/adb", targetBase: "adb", perm: 0o755},
		}, nil
	case "windows":
		return []platformToolFileSpec{
			{zipEntry: "platform-tools/AdbWinApi.dll", targetBase: "AdbWinApi.dll", perm: 0o755},
			{zipEntry: "platform-tools/AdbWinUsbApi.dll", targetBase: "AdbWinUsbApi.dll", perm: 0o755},
			{zipEntry: "platform-tools/adb.exe", targetBase: "adb.exe", perm: 0o755},
		}, nil
	default:
		return nil, fmt.Errorf("deps: unsupported GOOS %q for automatic platform-tools download", goos)
	}
}

func stageZipEntryTemp(zf *zip.File, dir string, perm os.FileMode) (string, error) {
	rc, err := zf.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	tmpFile, err := os.CreateTemp(dir, ".extract-*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := tmpFile.Name()
	success := false
	defer func() {
		_ = tmpFile.Close()
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	n, err := io.Copy(tmpFile, io.LimitReader(rc, maxExtractedBinarySizeByte+1))
	if err != nil {
		return "", err
	}
	if n > maxExtractedBinarySizeByte {
		return "", fmt.Errorf("extracted entry %q exceeds max size (%d bytes)", zf.Name, maxExtractedBinarySizeByte)
	}
	if err := tmpFile.Sync(); err != nil {
		return "", err
	}
	if err := tmpFile.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return "", err
	}
	success = true
	return tmpPath, nil
}

func writeBytesAtomic(dstPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(dir, ".atomic-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	success := false
	defer func() {
		_ = tmpFile.Close()
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	success = true
	return nil
}

var defaultUnixBinarySearchDirs = []string{
	"/opt/homebrew/bin",
	"/usr/local/bin",
	"/usr/bin",
	"/opt/local/bin",
}

// ResolveBinary locates an external executable by name.
// It tries exec.LookPath first and, on macOS/Unix hosts, falls back to standard
// Homebrew and system binary directories so GUI / launchd processes with minimal
// PATH can still locate tools such as hdc, ffmpeg, xcrun, or ios_webkit_debug_proxy.
func ResolveBinary(name string) (string, error) {
	return resolveBinaryWith(name, runtime.GOOS, exec.LookPath, defaultUnixBinarySearchDirs)
}

func resolveBinaryWith(
	name string,
	goos string,
	lookPath func(string) (string, error),
	fallbackDirs []string,
) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("deps: binary name must not be empty")
	}

	var lookErr error
	if lookPath != nil {
		if found, err := lookPath(trimmed); err == nil && strings.TrimSpace(found) != "" {
			return found, nil
		} else {
			lookErr = err
		}
	}

	// Only probe fallback directories for bare binary names on Unix/macOS hosts.
	if goos == "windows" || strings.ContainsAny(trimmed, `/\`) {
		if lookErr != nil {
			return "", lookErr
		}
		return "", &exec.Error{Name: trimmed, Err: exec.ErrNotFound}
	}

	for _, dir := range fallbackDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		candidate := filepath.Join(dir, trimmed)
		if isExecutableFile(candidate) {
			return candidate, nil
		}
	}

	if lookErr != nil {
		return "", lookErr
	}
	return "", &exec.Error{Name: trimmed, Err: exec.ErrNotFound}
}

func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

func isExecutableFile(p string) bool {
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}

func fileMatchesSHA256(p, expectedHex string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), expectedHex)
}
