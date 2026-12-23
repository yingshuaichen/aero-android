package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yingshuaichen/aero-android/pkg/android"
	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

type fakeAndroidBackend struct{}

func (fakeAndroidBackend) DiscoverDevices(context.Context) ([]protocol.DeviceSnapshot, error) {
	return []protocol.DeviceSnapshot{{Serial: "PIXEL_001", Platform: protocol.PlatformAndroid, Brand: "Google", Model: "Pixel 9", OSVersion: "Android 15", SDKInt: 35, Width: 1080, Height: 2424}}, nil
}
func (fakeAndroidBackend) Doctor(context.Context) []android.DoctorReportItem {
	return []android.DoctorReportItem{{ID: "adb_server", Status: "ok", Summary: "ok"}}
}
func (fakeAndroidBackend) InspectStatus(context.Context, string) (protocol.AndroidControlStatus, error) {
	return protocol.AndroidControlStatus{Serial: "PIXEL_001", U2Resident: true, IMEInstalled: true}, nil
}
func (fakeAndroidBackend) Screenshot(context.Context, string) ([]byte, string, error) {
	return []byte{0x89, 'P', 'N', 'G'}, "image/png", nil
}
func (fakeAndroidBackend) DumpUI(context.Context, string) (protocol.UIHierarchyResult, error) {
	return protocol.UIHierarchyResult{
		Serial: "PIXEL_001", SnapshotID: "snap_and1", DumpSource: protocol.UIDumpSourceAeroU2,
		CompactElements: []protocol.CompactUIElement{{Ref: "#E1", Text: "Sign In", CenterX: 540, CenterY: 1200}},
	}, nil
}
func (fakeAndroidBackend) TapRef(_ context.Context, _, ref, snap string) (protocol.CompactUIElement, error) {
	if snap != "" && snap != "snap_and1" {
		return protocol.CompactUIElement{}, protocol.ErrStaleSnapshot
	}
	return protocol.CompactUIElement{Ref: ref, Text: "Sign In", CenterX: 540, CenterY: 1200}, nil
}
func (fakeAndroidBackend) InputRef(context.Context, string, string, string, string) error { return nil }
func (fakeAndroidBackend) ExecuteAction(context.Context, protocol.AutomationActionPayload) (protocol.AutomationActionResult, error) {
	return protocol.AutomationActionResult{Message: "ok"}, nil
}
func (fakeAndroidBackend) PressNamedKey(context.Context, string, string) error { return nil }
func (fakeAndroidBackend) ListApps(context.Context, string, bool) ([]protocol.AppPackageInfo, error) {
	return []protocol.AppPackageInfo{{PackageName: "com.example.android"}}, nil
}
func (fakeAndroidBackend) InstallApp(context.Context, string, string) error   { return nil }
func (fakeAndroidBackend) LaunchApp(context.Context, string, string) error    { return nil }
func (fakeAndroidBackend) StopApp(context.Context, string, string) error      { return nil }
func (fakeAndroidBackend) UninstallApp(context.Context, string, string) error { return nil }
func (fakeAndroidBackend) ClearAppData(context.Context, string, string) error { return nil }
func (fakeAndroidBackend) DumpLogs(context.Context, string, int, string) ([]string, error) {
	return []string{"I ActivityManager: Displayed"}, nil
}
func (fakeAndroidBackend) ListFiles(context.Context, string, string) ([]protocol.DeviceFileEntry, error) {
	return []protocol.DeviceFileEntry{{Name: "demo.apk", Path: "/sdcard/Download/demo.apk", SizeBytes: 128}}, nil
}
func (fakeAndroidBackend) PushFile(context.Context, string, string, string) (protocol.FilePushResult, error) {
	return protocol.FilePushResult{RemotePath: "/sdcard/Download/demo.apk", SizeBytes: 128}, nil
}
func (fakeAndroidBackend) PullFile(context.Context, string, string) ([]byte, error) {
	return []byte("ok"), nil
}
func (fakeAndroidBackend) EnableWirelessADB(context.Context, string, int) (string, error) {
	return "192.168.1.99:5555", nil
}
func (fakeAndroidBackend) ListWebViews(context.Context, string) ([]protocol.WebViewTarget, error) {
	return []protocol.WebViewTarget{{ID: "wv-1", SocketName: "webview_devtools_remote_42", Title: "Checkout"}}, nil
}
func (fakeAndroidBackend) EvalWebView(context.Context, string, string, string, string) (protocol.WebViewEvalResult, error) {
	return protocol.WebViewEvalResult{Result: "Checkout", Type: "string"}, nil
}
func (fakeAndroidBackend) GetToasts(context.Context, string) ([]protocol.AndroidToastEvent, error) {
	return []protocol.AndroidToastEvent{{PackageName: "com.example.android", Text: "Saved!", TimestampMs: 1700000000000}}, nil
}

func TestAndroidMCPServer_24ToolsAndSmartProxy(t *testing.T) {
	srv := NewServer("0.1.0", fakeAndroidBackend{})
	if len(srv.Tools()) != 24 {
		t.Fatalf("expected 24 MCP tools, got %d", len(srv.Tools()))
	}

	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_toasts","arguments":{}}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tap","arguments":{"ref":"#E1","expectedSnapshotId":"wrong"}}}` + "\n")
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), in, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], `"aero-android"`) || !strings.Contains(lines[1], "Saved!") || !strings.Contains(lines[2], "STALE_SNAPSHOT") {
		t.Fatalf("unexpected stdio replies: %s", out.String())
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "name": "aero-android"})
	})
	mux.Handle("/api/v1/mcp", srv)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	var proxyOut bytes.Buffer
	if err := srv.ServeStdioSmart(context.Background(), ts.URL, false,
		strings.NewReader(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"enable_wireless_adb","arguments":{}}}`+"\n"),
		&proxyOut, &bytes.Buffer{}); err != nil {
		t.Fatalf("ServeStdioSmart: %v", err)
	}
	if !strings.Contains(proxyOut.String(), "192.168.1.99:5555") {
		t.Fatalf("expected proxied wireless reply, got: %s", proxyOut.String())
	}

	tmp := t.TempDir()
	res, err := InstallClientConfig(InstallOptions{Client: "codex", BinaryPath: "/usr/local/bin/aero-android", HomeDir: tmp})
	if err != nil {
		t.Fatalf("InstallClientConfig: %v", err)
	}
	raw, _ := os.ReadFile(res.TargetPath)
	if !strings.Contains(string(raw), `"aero-android"`) {
		t.Fatalf("expected aero-android in written config: %s", string(raw))
	}
	if _, err := InstallSkill(SkillInstallOptions{Target: "codex", HomeDir: tmp}); err != nil {
		t.Fatalf("InstallSkill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, ".codex", "skills", "aero-android", "SKILL.md")); err != nil {
		t.Fatalf("SKILL.md missing: %v", err)
	}
}
