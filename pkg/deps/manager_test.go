package deps

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveScrcpyServer_PriorityAndChecksum(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("AERO_ANDROID_HOME", "")
	t.Setenv("AEROTEST_HOME", homeDir)
	t.Setenv("AERO_ANDROID_SCRCPY_SERVER_PATH", "")
	t.Setenv("AEROTEST_SCRCPY_SERVER_PATH", "")

	mgr := NewManager()

	// 1. Default: extract embedded scrcpy-server v2.7 to <homeDir>/cache/scrcpy-server-v2.7.jar
	extractedPath, err := mgr.ResolveScrcpyServer()
	if err != nil {
		t.Fatalf("ResolveScrcpyServer() unexpected error: %v", err)
	}
	wantCachePath := filepath.Join(homeDir, "cache", "scrcpy-server-v2.7.jar")
	if extractedPath != wantCachePath {
		t.Fatalf("extracted path = %q, want %q", extractedPath, wantCachePath)
	}
	data, err := os.ReadFile(extractedPath)
	if err != nil {
		t.Fatalf("read extracted jar: %v", err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != EmbeddedScrcpyServerSHA256 {
		t.Fatalf("extracted jar sha256 = %s, want %s", got, EmbeddedScrcpyServerSHA256)
	}

	// 2. Corrupted cache file must be detected via SHA-256 and atomically re-extracted
	if err := os.WriteFile(extractedPath, []byte("corrupted-jar-bytes"), 0o644); err != nil {
		t.Fatalf("corrupt cache jar: %v", err)
	}
	healedPath, err := mgr.ResolveScrcpyServer()
	if err != nil {
		t.Fatalf("ResolveScrcpyServer() self-heal error: %v", err)
	}
	if healedPath != wantCachePath {
		t.Fatalf("healed path = %q, want %q", healedPath, wantCachePath)
	}
	healedData, err := os.ReadFile(healedPath)
	if err != nil {
		t.Fatalf("read healed jar: %v", err)
	}
	healedSum := sha256.Sum256(healedData)
	if got := hex.EncodeToString(healedSum[:]); got != EmbeddedScrcpyServerSHA256 {
		t.Fatalf("healed jar sha256 = %s, want %s", got, EmbeddedScrcpyServerSHA256)
	}

	// 3. <homeDir>/plugins/scrcpy-server.jar overrides embedded cache
	pluginDir := filepath.Join(homeDir, "plugins")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}
	pluginJar := filepath.Join(pluginDir, "scrcpy-server.jar")
	if err := os.WriteFile(pluginJar, []byte("hot-updated-plugin-jar"), 0o644); err != nil {
		t.Fatalf("write plugin jar: %v", err)
	}
	gotPlugin, err := mgr.ResolveScrcpyServer()
	if err != nil {
		t.Fatalf("ResolveScrcpyServer() plugin override error: %v", err)
	}
	if gotPlugin != pluginJar {
		t.Fatalf("plugin override path = %q, want %q", gotPlugin, pluginJar)
	}

	// 4. AEROTEST_SCRCPY_SERVER_PATH env var takes highest priority when file exists
	envJar := filepath.Join(t.TempDir(), "custom-scrcpy.jar")
	if err := os.WriteFile(envJar, []byte("env-custom-jar"), 0o644); err != nil {
		t.Fatalf("write env jar: %v", err)
	}
	t.Setenv("AEROTEST_SCRCPY_SERVER_PATH", envJar)
	gotEnv, err := mgr.ResolveScrcpyServer()
	if err != nil {
		t.Fatalf("ResolveScrcpyServer() env override error: %v", err)
	}
	if gotEnv != envJar {
		t.Fatalf("env override path = %q, want %q", gotEnv, envJar)
	}

	// Non-existent AEROTEST_SCRCPY_SERVER_PATH falls back gracefully to plugin/cache
	t.Setenv("AEROTEST_SCRCPY_SERVER_PATH", filepath.Join(homeDir, "missing.jar"))
	gotFallback, err := mgr.ResolveScrcpyServer()
	if err != nil {
		t.Fatalf("ResolveScrcpyServer() missing env fallback error: %v", err)
	}
	if gotFallback != pluginJar {
		t.Fatalf("fallback path = %q, want %q", gotFallback, pluginJar)
	}
}

func TestResolveScrcpyServer_ConcurrentExtract(t *testing.T) {
	homeDir := t.TempDir()
	mgr := NewManagerWithConfig(Config{HomeDir: homeDir})
	t.Setenv("AERO_ANDROID_SCRCPY_SERVER_PATH", "")
	t.Setenv("AEROTEST_SCRCPY_SERVER_PATH", "")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := mgr.ResolveScrcpyServer()
			if err != nil {
				t.Errorf("concurrent ResolveScrcpyServer() error: %v", err)
				return
			}
			if p == "" {
				t.Errorf("empty path returned")
			}
		}()
	}
	wg.Wait()
}

func TestResolveADB_PriorityOrder(t *testing.T) {
	homeDir := t.TempDir()
	emptyPathDir := t.TempDir()
	systemPathDir := t.TempDir()

	t.Setenv("AERO_ANDROID_HOME", "")
	t.Setenv("AEROTEST_HOME", homeDir)
	t.Setenv("AERO_ANDROID_ADB_PATH", "")
	t.Setenv("AEROTEST_ADB_PATH", "")
	t.Setenv("PATH", systemPathDir)

	// Create fake system adb in PATH
	sysADB := filepath.Join(systemPathDir, "adb")
	if err := os.WriteFile(sysADB, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write sys adb: %v", err)
	}

	mgr := NewManagerWithConfig(Config{HomeDir: homeDir, GOOS: "darwin"})

	// Step 3: resolves via exec.LookPath("adb")
	gotSys, err := mgr.ResolveADB(context.Background())
	if err != nil {
		t.Fatalf("ResolveADB() LookPath error: %v", err)
	}
	if gotSys != sysADB {
		t.Fatalf("LookPath adb = %q, want %q", gotSys, sysADB)
	}

	// Step 2: <homeDir>/bin/adb overrides system PATH
	t.Setenv("PATH", emptyPathDir)
	homeBinDir := filepath.Join(homeDir, "bin")
	if err := os.MkdirAll(homeBinDir, 0o755); err != nil {
		t.Fatalf("mkdir home bin: %v", err)
	}
	homeADB := filepath.Join(homeBinDir, "adb")
	if err := os.WriteFile(homeADB, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write home adb: %v", err)
	}
	gotHome, err := mgr.ResolveADB(context.Background())
	if err != nil {
		t.Fatalf("ResolveADB() home bin error: %v", err)
	}
	if gotHome != homeADB {
		t.Fatalf("home bin adb = %q, want %q", gotHome, homeADB)
	}

	// Step 1: AEROTEST_ADB_PATH overrides <homeDir>/bin/adb
	envADB := filepath.Join(t.TempDir(), "custom-adb")
	if err := os.WriteFile(envADB, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write env adb: %v", err)
	}
	t.Setenv("AEROTEST_ADB_PATH", envADB)
	gotEnv, err := mgr.ResolveADB(context.Background())
	if err != nil {
		t.Fatalf("ResolveADB() env error: %v", err)
	}
	if gotEnv != envADB {
		t.Fatalf("env adb = %q, want %q", gotEnv, envADB)
	}
}

func buildInMemoryPlatformToolsZip(t *testing.T, entries map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestResolveADB_DownloadZipUnixAndWindows(t *testing.T) {
	darwinZip, darwinSHA := buildInMemoryPlatformToolsZip(t, map[string]string{
		"platform-tools/adb":         "#!/bin/sh\necho fake-darwin-adb\n",
		"platform-tools/fastboot":    "unused-binary",
		"platform-tools/../evil.txt": "zip-slip-attempt",
	})
	winZip, winSHA := buildInMemoryPlatformToolsZip(t, map[string]string{
		"platform-tools/adb.exe":          "MZ-fake-adb-exe",
		"platform-tools/AdbWinApi.dll":    "MZ-fake-win-api-dll",
		"platform-tools/AdbWinUsbApi.dll": "MZ-fake-win-usb-dll",
	})

	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		switch r.URL.Path {
		case "/platform-tools-latest-darwin.zip":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(darwinZip)
		case "/platform-tools-latest-windows.zip":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(winZip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	emptyPath := t.TempDir()
	t.Setenv("PATH", emptyPath)
	t.Setenv("AERO_ANDROID_ADB_PATH", "")
	t.Setenv("AEROTEST_ADB_PATH", "")
	t.Setenv("AERO_ANDROID_MIRROR_BASE_URL", "")
	t.Setenv("AEROTEST_MIRROR_BASE_URL", srv.URL)
	t.Setenv("AERO_ANDROID_ADB_SHA256", "")

	// 1. Test SHA-256 mismatch rejection
	t.Run("sha256_mismatch_rejected", func(t *testing.T) {
		homeDir := t.TempDir()
		t.Setenv("AEROTEST_ADB_SHA256", strings.Repeat("0", 64))
		mgr := NewManagerWithConfig(Config{HomeDir: homeDir, GOOS: "darwin", HTTPClient: srv.Client()})
		if _, err := mgr.ResolveADB(context.Background()); err == nil {
			t.Fatal("expected SHA-256 mismatch error, got nil")
		}
	})

	// 2. Test Darwin download + SHA-256 verification + 0755 permissions + Zip Slip ignored
	t.Run("darwin_download_and_extract", func(t *testing.T) {
		homeDir := t.TempDir()
		t.Setenv("AEROTEST_ADB_SHA256", darwinSHA)
		mgr := NewManagerWithConfig(Config{HomeDir: homeDir, GOOS: "darwin", HTTPClient: srv.Client()})

		adbPath, err := mgr.ResolveADB(context.Background())
		if err != nil {
			t.Fatalf("ResolveADB() download error: %v", err)
		}
		wantPath := filepath.Join(homeDir, "bin", "adb")
		if adbPath != wantPath {
			t.Fatalf("adbPath = %q, want %q", adbPath, wantPath)
		}
		info, err := os.Stat(adbPath)
		if err != nil {
			t.Fatalf("stat extracted adb: %v", err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected executable permissions 0755, got %v", info.Mode().Perm())
		}
		if _, err := os.Stat(filepath.Join(homeDir, "evil.txt")); !os.IsNotExist(err) {
			t.Fatalf("zip-slip file should not have been extracted")
		}
	})

	// 3. Test Windows download extracts adb.exe + AdbWinApi.dll + AdbWinUsbApi.dll
	t.Run("windows_download_with_dlls", func(t *testing.T) {
		homeDir := t.TempDir()
		t.Setenv("AEROTEST_ADB_SHA256", winSHA)
		mgr := NewManagerWithConfig(Config{HomeDir: homeDir, GOOS: "windows", HTTPClient: srv.Client()})

		adbPath, err := mgr.ResolveADB(context.Background())
		if err != nil {
			t.Fatalf("ResolveADB() windows download error: %v", err)
		}
		wantExe := filepath.Join(homeDir, "bin", "adb.exe")
		if adbPath != wantExe {
			t.Fatalf("windows adbPath = %q, want %q", adbPath, wantExe)
		}
		for _, name := range []string{"adb.exe", "AdbWinApi.dll", "AdbWinUsbApi.dll"} {
			if _, err := os.Stat(filepath.Join(homeDir, "bin", name)); err != nil {
				t.Fatalf("expected %s to be extracted: %v", name, err)
			}
		}
	})

	// 3b. Windows fast-path must verify companion DLLs exist, and broken archives must leave zero partial files
	t.Run("windows_partial_bin_healed_and_failed_extract_cleaned", func(t *testing.T) {
		// Case A: broken zip missing AdbWinUsbApi.dll must fail and leave no partial adb.exe or AdbWinApi.dll
		brokenWinZip, _ := buildInMemoryPlatformToolsZip(t, map[string]string{
			"platform-tools/adb.exe":       "MZ-fake-adb-exe",
			"platform-tools/AdbWinApi.dll": "MZ-fake-win-api-dll",
		})
		brokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(brokenWinZip)
		}))
		defer brokenSrv.Close()

		cleanHome := t.TempDir()
		t.Setenv("AEROTEST_MIRROR_BASE_URL", brokenSrv.URL)
		t.Setenv("AEROTEST_ADB_SHA256", "")
		brokenMgr := NewManagerWithConfig(Config{
			HomeDir:    cleanHome,
			GOOS:       "windows",
			HTTPClient: brokenSrv.Client(),
			LookPath:   func(string) (string, error) { return "", os.ErrNotExist },
		})
		if _, err := brokenMgr.ResolveADB(context.Background()); err == nil {
			t.Fatal("expected error when Windows zip is missing AdbWinUsbApi.dll")
		}
		entries, err := os.ReadDir(filepath.Join(cleanHome, "bin"))
		if err == nil && len(entries) > 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("expected clean bin directory on failed Windows extraction, found: %v", names)
		}

		// Case B: pre-existing adb.exe without companion DLLs must NOT short-circuit ResolveADB fast-path
		partialHome := t.TempDir()
		partialBinDir := filepath.Join(partialHome, "bin")
		if err := os.MkdirAll(partialBinDir, 0o755); err != nil {
			t.Fatalf("mkdir partial bin: %v", err)
		}
		if err := os.WriteFile(filepath.Join(partialBinDir, "adb.exe"), []byte("stale-exe-without-dlls"), 0o755); err != nil {
			t.Fatalf("write partial adb.exe: %v", err)
		}

		t.Setenv("AEROTEST_MIRROR_BASE_URL", srv.URL)
		t.Setenv("AEROTEST_ADB_SHA256", winSHA)
		healMgr := NewManagerWithConfig(Config{
			HomeDir:    partialHome,
			GOOS:       "windows",
			HTTPClient: srv.Client(),
			LookPath:   func(string) (string, error) { return "", os.ErrNotExist },
		})
		healedExe, err := healMgr.ResolveADB(context.Background())
		if err != nil {
			t.Fatalf("ResolveADB() heal partial windows install error: %v", err)
		}
		for _, name := range []string{"adb.exe", "AdbWinApi.dll", "AdbWinUsbApi.dll"} {
			if _, err := os.Stat(filepath.Join(partialBinDir, name)); err != nil {
				t.Fatalf("expected %s after healing partial Windows install: %v", name, err)
			}
		}
		exeBytes, err := os.ReadFile(healedExe)
		if err != nil || string(exeBytes) != "MZ-fake-adb-exe" {
			t.Fatalf("expected adb.exe to be refreshed from archive, got %q (err=%v)", string(exeBytes), err)
		}
	})

	// 4. Test context timeout aborts hung download
	t.Run("download_timeout", func(t *testing.T) {
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer slowSrv.Close()

		t.Setenv("AEROTEST_MIRROR_BASE_URL", slowSrv.URL)
		t.Setenv("AEROTEST_ADB_SHA256", "")
		homeDir := t.TempDir()
		mgr := NewManagerWithConfig(Config{
			HomeDir:         homeDir,
			GOOS:            "linux",
			HTTPClient:      slowSrv.Client(),
			DownloadTimeout: 60 * time.Millisecond,
		})

		start := time.Now()
		_, err := mgr.ResolveADB(context.Background())
		if err == nil {
			t.Fatal("expected timeout error from slow mirror, got nil")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("download timeout took too long: %v", time.Since(start))
		}
	})
}

func TestResolveBinary(t *testing.T) {
	t.Run("lookpath_wins_first", func(t *testing.T) {
		fallbackDir := t.TempDir()
		fallbackBin := filepath.Join(fallbackDir, "ffmpeg")
		if err := os.WriteFile(fallbackBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write fallback bin: %v", err)
		}

		got, err := resolveBinaryWith(
			"ffmpeg",
			"darwin",
			func(name string) (string, error) { return "/custom/path/" + name, nil },
			[]string{fallbackDir},
		)
		if err != nil {
			t.Fatalf("resolveBinaryWith() unexpected error: %v", err)
		}
		if got != "/custom/path/ffmpeg" {
			t.Fatalf("resolveBinaryWith() = %q, want %q", got, "/custom/path/ffmpeg")
		}
	})

	t.Run("unix_fallback_dirs_priority_and_exec_bit", func(t *testing.T) {
		homebrewDir := t.TempDir()
		usrLocalDir := t.TempDir()
		usrBinDir := t.TempDir()
		macPortsDir := t.TempDir()

		// Non-executable file in first dir must be skipped
		nonExec := filepath.Join(homebrewDir, "hdc")
		if err := os.WriteFile(nonExec, []byte("not-executable"), 0o644); err != nil {
			t.Fatalf("write non-exec file: %v", err)
		}
		// Directory with same name in second dir must be skipped
		if err := os.MkdirAll(filepath.Join(usrLocalDir, "hdc"), 0o755); err != nil {
			t.Fatalf("mkdir colliding dir: %v", err)
		}
		// Executable in third dir should be picked over fourth dir
		usrBinHDC := filepath.Join(usrBinDir, "hdc")
		if err := os.WriteFile(usrBinHDC, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write usr/bin hdc: %v", err)
		}
		macPortsHDC := filepath.Join(macPortsDir, "hdc")
		if err := os.WriteFile(macPortsHDC, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write opt/local/bin hdc: %v", err)
		}

		notFound := func(name string) (string, error) {
			return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
		}

		got, err := resolveBinaryWith("hdc", "darwin", notFound, []string{
			homebrewDir, usrLocalDir, usrBinDir, macPortsDir,
		})
		if err != nil {
			t.Fatalf("resolveBinaryWith() unexpected error: %v", err)
		}
		if got != usrBinHDC {
			t.Fatalf("resolveBinaryWith() = %q, want %q", got, usrBinHDC)
		}

		// Once executable exists in homebrewDir, it takes highest fallback priority
		if err := os.Chmod(nonExec, 0o755); err != nil {
			t.Fatalf("chmod homebrew hdc: %v", err)
		}
		gotHomebrew, err := resolveBinaryWith("hdc", "darwin", notFound, []string{
			homebrewDir, usrLocalDir, usrBinDir, macPortsDir,
		})
		if err != nil {
			t.Fatalf("resolveBinaryWith() homebrew error: %v", err)
		}
		if gotHomebrew != nonExec {
			t.Fatalf("resolveBinaryWith() = %q, want %q", gotHomebrew, nonExec)
		}
	})

	t.Run("windows_and_path_separator_and_empty_rejected", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "ffmpeg")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write bin: %v", err)
		}
		notFound := func(name string) (string, error) {
			return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
		}

		if _, err := resolveBinaryWith("ffmpeg", "windows", notFound, []string{dir}); err == nil {
			t.Fatal("expected windows not to probe Unix fallback dirs")
		}
		if _, err := resolveBinaryWith("sub/ffmpeg", "darwin", notFound, []string{dir}); err == nil {
			t.Fatal("expected name containing path separator not to probe fallback dirs")
		}
		if _, err := resolveBinaryWith("   ", "darwin", notFound, []string{dir}); err == nil {
			t.Fatal("expected empty binary name to fail")
		}
	})

	t.Run("default_search_dirs_include_homebrew_and_system_paths", func(t *testing.T) {
		want := []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/opt/local/bin"}
		if strings.Join(defaultUnixBinarySearchDirs, ",") != strings.Join(want, ",") {
			t.Fatalf("defaultUnixBinarySearchDirs = %v, want %v", defaultUnixBinarySearchDirs, want)
		}

		// Verify exported ResolveBinary finds a binary via PATH or fallback dirs
		dir := t.TempDir()
		customBin := filepath.Join(dir, "aerotest-test-tool")
		if err := os.WriteFile(customBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write customBin: %v", err)
		}
		t.Setenv("PATH", dir)
		got, err := ResolveBinary("aerotest-test-tool")
		if err != nil {
			t.Fatalf("ResolveBinary() error: %v", err)
		}
		if got != customBin {
			t.Fatalf("ResolveBinary() = %q, want %q", got, customBin)
		}
	})
}

func TestBrandEnvAliasPrecedence(t *testing.T) {
	legacyHome := t.TempDir()
	brandHome := t.TempDir()
	t.Setenv("AEROTEST_HOME", legacyHome)
	t.Setenv("AERO_ANDROID_HOME", "")

	mgr := NewManager()
	gotHome, err := mgr.HomeDir()
	if err != nil || gotHome != legacyHome {
		t.Fatalf("HomeDir() legacy fallback = %q, err=%v; want %q", gotHome, err, legacyHome)
	}

	t.Setenv("AERO_ANDROID_HOME", brandHome)
	gotHome, err = mgr.HomeDir()
	if err != nil || gotHome != brandHome {
		t.Fatalf("HomeDir() AERO_ANDROID_HOME precedence = %q, err=%v; want %q", gotHome, err, brandHome)
	}

	// File path overrides: AERO_ANDROID_* takes priority over AEROTEST_*
	legacyScrcpy := filepath.Join(t.TempDir(), "legacy-scrcpy.jar")
	brandScrcpy := filepath.Join(t.TempDir(), "brand-scrcpy.jar")
	_ = os.WriteFile(legacyScrcpy, []byte("legacy"), 0o644)
	_ = os.WriteFile(brandScrcpy, []byte("brand"), 0o644)
	t.Setenv("AEROTEST_SCRCPY_SERVER_PATH", legacyScrcpy)
	t.Setenv("AERO_ANDROID_SCRCPY_SERVER_PATH", brandScrcpy)
	if got, err := mgr.ResolveScrcpyServer(); err != nil || got != brandScrcpy {
		t.Fatalf("ResolveScrcpyServer() = %q, err=%v; want %q", got, err, brandScrcpy)
	}

	legacyIME := filepath.Join(t.TempDir(), "legacy-ime.apk")
	brandIME := filepath.Join(t.TempDir(), "brand-ime.apk")
	_ = os.WriteFile(legacyIME, []byte("legacy"), 0o644)
	_ = os.WriteFile(brandIME, []byte("brand"), 0o644)
	t.Setenv("AEROTEST_IME_APK_PATH", legacyIME)
	t.Setenv("AERO_ANDROID_IME_APK_PATH", "")
	if got, err := mgr.ResolveAeroTestIME(); err != nil || got != legacyIME {
		t.Fatalf("ResolveAeroTestIME() legacy = %q, err=%v; want %q", got, err, legacyIME)
	}
	t.Setenv("AERO_ANDROID_IME_APK_PATH", brandIME)
	if got, err := mgr.ResolveAeroTestIME(); err != nil || got != brandIME {
		t.Fatalf("ResolveAeroTestIME() brand = %q, err=%v; want %q", got, err, brandIME)
	}

	legacyADB := filepath.Join(t.TempDir(), "legacy-adb")
	brandADB := filepath.Join(t.TempDir(), "brand-adb")
	_ = os.WriteFile(legacyADB, []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(brandADB, []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("AEROTEST_ADB_PATH", legacyADB)
	t.Setenv("AERO_ANDROID_ADB_PATH", brandADB)
	if got, err := mgr.ResolveADB(context.Background()); err != nil || got != brandADB {
		t.Fatalf("ResolveADB() brand = %q, err=%v; want %q", got, err, brandADB)
	}

	// Mirror base URL & SHA-256: AERO_ANDROID_* takes priority over AEROTEST_*
	zipBytes, zipSHA := buildInMemoryPlatformToolsZip(t, map[string]string{
		"platform-tools/adb": "#!/bin/sh\necho brand-mirror-adb\n",
	})
	brandSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(zipBytes)
	}))
	defer brandSrv.Close()
	t.Setenv("AEROTEST_ADB_PATH", "")
	t.Setenv("AERO_ANDROID_ADB_PATH", "")
	t.Setenv("AEROTEST_MIRROR_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("AERO_ANDROID_MIRROR_BASE_URL", brandSrv.URL)
	t.Setenv("AEROTEST_ADB_SHA256", strings.Repeat("0", 64))
	t.Setenv("AERO_ANDROID_ADB_SHA256", zipSHA)
	dlMgr := NewManagerWithConfig(Config{
		HomeDir:    t.TempDir(),
		GOOS:       "darwin",
		HTTPClient: brandSrv.Client(),
		LookPath:   func(string) (string, error) { return "", os.ErrNotExist },
	})
	if got, err := dlMgr.ResolveADB(context.Background()); err != nil || !strings.HasSuffix(got, filepath.Join("bin", "adb")) {
		t.Fatalf("ResolveADB() brand mirror/sha256 = %q, err=%v", got, err)
	}
}
