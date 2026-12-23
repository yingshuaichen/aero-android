package android

import (
	"context"
	"testing"

	"github.com/yingshuaichen/aero-android/pkg/deps"
)

func TestManager_DoctorVerifiesEmbeddedAssets(t *testing.T) {
	home := t.TempDir()
	mgr := NewManager(ManagerConfig{
		ADBAddr: "127.0.0.1:1",
		Deps:    deps.NewManagerWithConfig(deps.Config{HomeDir: home}),
	})
	checks := mgr.Doctor(context.Background())

	seen := map[string]string{}
	for _, c := range checks {
		seen[c.ID] = c.Status
	}
	for _, id := range []string{"scrcpy_server", "aero_ime", "aero_u2"} {
		if seen[id] != "ok" {
			t.Fatalf("expected embedded asset %q status=ok, got %q (all=%+v)", id, seen[id], checks)
		}
	}
	if seen["adb_server"] != "error" {
		t.Fatalf("expected unreachable ADB 127.0.0.1:1 to report error, got %q", seen["adb_server"])
	}
}

func TestNormalizeCompactRefAndLSParser(t *testing.T) {
	if got := normalizeCompactRef("@e3"); got != "#E3" {
		t.Fatalf("normalizeCompactRef(@e3) = %q", got)
	}
	if got := normalizeCompactRef("E12"); got != "#E12" {
		t.Fatalf("normalizeCompactRef(E12) = %q", got)
	}
	if got := normalizeCompactRef("invalid"); got != "" {
		t.Fatalf("expected empty ref for invalid input, got %q", got)
	}

	entries := parsePOSIXLSOutput("/sdcard/Download", "total 8\ndrwxrwx--x 2 root sdcard_rw 4096 2026-12-23 10:00 sub\n-rw-rw---- 1 root sdcard_rw 512 2026-12-23 10:01 app.apk\n")
	if len(entries) != 2 || !entries[0].IsDir || entries[0].Name != "sub" || entries[1].SizeBytes != 512 {
		t.Fatalf("unexpected parsePOSIXLSOutput: %+v", entries)
	}
}
