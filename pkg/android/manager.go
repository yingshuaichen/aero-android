package android

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/adb"
	"github.com/yingshuaichen/aero-android/pkg/deps"
	"github.com/yingshuaichen/aero-android/pkg/protocol"
	"github.com/yingshuaichen/aero-android/pkg/scrcpy"
	"github.com/yingshuaichen/aero-android/pkg/webview"
)

const DefaultRemoteDownloadDir = "/sdcard/Download"

// DoctorReportItem summarizes a single Android host/device diagnostic check.
type DoctorReportItem struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // "ok" | "warn" | "error"
	Summary string `json:"summary"`
	Hint    string `json:"hint,omitempty"`
}

// ManagerConfig configures the unified Pure-Go Android Manager.
type ManagerConfig struct {
	ADBAddr      string
	Deps         *deps.Manager
	ADB          *adb.Client
	DisableAudio bool
	EnableU2     bool
}

// Manager is the high-level Pure-Go Android SDK entry point powering the CLI,
// 60fps WebCodecs multi-tab Web Remote, and built-in 24-tool MCP Server.
type Manager struct {
	deps         *deps.Manager
	adb          *adb.Client
	disableAudio bool
	enableU2     bool

	mu         sync.RWMutex
	snapshots  map[string]protocol.UIHierarchyResult
	sessions   map[string]*scrcpy.Session
	u2Active   map[string]bool
	screenDims map[string][2]int
}

// NewManager constructs an Android Manager with sensible defaults.
func NewManager(cfg ManagerConfig) *Manager {
	d := cfg.Deps
	if d == nil {
		d = deps.NewManager()
	}
	c := cfg.ADB
	if c == nil {
		c = adb.NewClientWithConfig(adb.Config{
			Addr: cfg.ADBAddr,
			Deps: d,
		})
	}
	return &Manager{
		deps:         d,
		adb:          c,
		disableAudio: cfg.DisableAudio,
		enableU2:     cfg.EnableU2,
		snapshots:    make(map[string]protocol.UIHierarchyResult),
		sessions:     make(map[string]*scrcpy.Session),
		u2Active:     make(map[string]bool),
		screenDims:   make(map[string][2]int),
	}
}

// Close tears down all active Scrcpy sessions managed by this Manager.
func (m *Manager) Close() error {
	m.mu.Lock()
	active := make([]*scrcpy.Session, 0, len(m.sessions))
	for k, s := range m.sessions {
		if s != nil {
			active = append(active, s)
		}
		delete(m.sessions, k)
	}
	m.mu.Unlock()
	for _, s := range active {
		_ = s.Stop()
	}
	return nil
}

// ADB returns the underlying pure-Go ADB Smart Socket Client.
func (m *Manager) ADB() *adb.Client { return m.adb }

// Deps returns the embedded dependency manager (scrcpy-server v2.7, AeroTestIME, aero-u2.dex, adb).
func (m *Manager) Deps() *deps.Manager { return m.deps }

// DiscoverDevices enumerates connected Android USB & Wi-Fi devices and inspects their metadata.
func (m *Manager) DiscoverDevices(ctx context.Context) ([]protocol.DeviceSnapshot, error) {
	states, err := m.adb.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	serials := make([]string, 0, len(states))
	for ser, st := range states {
		if st == "device" {
			serials = append(serials, ser)
		}
	}
	sort.Strings(serials)

	out := make([]protocol.DeviceSnapshot, 0, len(serials))
	for _, ser := range serials {
		snap, iErr := m.adb.InspectDevice(ctx, ser)
		if iErr != nil {
			out = append(out, protocol.DeviceSnapshot{
				Serial:       ser,
				Platform:     protocol.PlatformAndroid,
				State:        protocol.DeviceStateIdle,
				LastOnlineAt: time.Now().UnixMilli(),
			})
			continue
		}
		out = append(out, snap)
	}
	return out, nil
}

// ResolveSerial returns `serial` when supplied, or auto-selects the sole connected Android device.
func (m *Manager) ResolveSerial(ctx context.Context, serial string) (string, error) {
	s := strings.TrimSpace(serial)
	if s != "" {
		return s, nil
	}
	devs, err := m.DiscoverDevices(ctx)
	if err != nil {
		return "", err
	}
	switch len(devs) {
	case 0:
		return "", errors.New("no online Android device detected (check USB debugging, authorization dialog, and `aero-android doctor`)")
	case 1:
		return devs[0].Serial, nil
	default:
		ids := make([]string, 0, len(devs))
		for _, d := range devs {
			ids = append(ids, d.Serial)
		}
		return "", fmt.Errorf("multiple Android devices online (%s); specify --serial", strings.Join(ids, ", "))
	}
}

// Doctor diagnoses local ADB server, embedded scrcpy-server v2.7, AeroTestIME, connected Android
// device authorization states, and Chinese-ROM security hints.
func (m *Manager) Doctor(ctx context.Context) []DoctorReportItem {
	checks := make([]DoctorReportItem, 0, 6)

	// 1. Embedded scrcpy-server v2.7
	if jarPath, err := m.deps.ResolveScrcpyServer(); err == nil {
		checks = append(checks, DoctorReportItem{
			ID:      "scrcpy_server",
			Status:  "ok",
			Summary: fmt.Sprintf("Embedded scrcpy-server %s verified (SHA-256) at %s", deps.EmbeddedScrcpyServerVersion, jarPath),
		})
	} else {
		checks = append(checks, DoctorReportItem{
			ID:      "scrcpy_server",
			Status:  "error",
			Summary: fmt.Sprintf("scrcpy-server resolution failed: %v", err),
		})
	}

	// 2. Embedded AeroTestIME
	if imePath, err := m.deps.ResolveAeroTestIME(); err == nil {
		checks = append(checks, DoctorReportItem{
			ID:      "aero_ime",
			Status:  "ok",
			Summary: fmt.Sprintf("Embedded UTF-8/CJK IME %s verified at %s", deps.EmbeddedAeroTestIMEVersion, imePath),
		})
	} else {
		checks = append(checks, DoctorReportItem{
			ID:      "aero_ime",
			Status:  "warn",
			Summary: fmt.Sprintf("Embedded IME unavailable: %v", err),
		})
	}

	// 2B. Embedded zero-install aero-u2.dex
	if dexPath, err := m.deps.ResolveAeroU2Dex(); err == nil {
		checks = append(checks, DoctorReportItem{
			ID:      "aero_u2",
			Status:  "ok",
			Summary: fmt.Sprintf("Embedded zero-install aero-u2.dex %s verified (SHA-256) at %s", deps.EmbeddedAeroU2Version, dexPath),
		})
	} else {
		checks = append(checks, DoctorReportItem{
			ID:      "aero_u2",
			Status:  "warn",
			Summary: fmt.Sprintf("Embedded aero-u2.dex unavailable: %v", err),
		})
	}

	// 3. ADB Smart Socket reachability
	states, listErr := m.adb.ListDevices(ctx)
	if listErr != nil {
		checks = append(checks, DoctorReportItem{
			ID:      "adb_server",
			Status:  "error",
			Summary: fmt.Sprintf("ADB 5037 Smart Socket unreachable at %s: %v", m.adb.Addr(), listErr),
			Hint:    "Run `adb start-server` or ensure Android Platform Tools is installed (or set AEROTEST_ADB_SERVER_ADDR).",
		})
		return checks
	}
	checks = append(checks, DoctorReportItem{
		ID:      "adb_server",
		Status:  "ok",
		Summary: fmt.Sprintf("Pure-Go ADB Smart Socket connected at %s (%s)", m.adb.Addr(), runtime.GOOS+"/"+runtime.GOARCH),
	})

	online := 0
	var unauth, offline []string
	var onlineSerials []string
	for ser, st := range states {
		switch st {
		case "device":
			online++
			onlineSerials = append(onlineSerials, ser)
		case "unauthorized":
			unauth = append(unauth, ser)
		default:
			offline = append(offline, ser)
		}
	}
	sort.Strings(onlineSerials)

	if online == 0 {
		hint := "Enable Developer Options -> USB Debugging on Android, connect USB, and tap 'Always allow from this computer'."
		if len(unauth) > 0 {
			hint = fmt.Sprintf("Unauthorized device(s): %s — unlock the phone screen and accept the RSA USB debugging dialog.", strings.Join(unauth, ", "))
		} else if len(offline) > 0 {
			hint = fmt.Sprintf("Offline device(s): %s — replug USB cable or run `adb reconnect`.", strings.Join(offline, ", "))
		}
		checks = append(checks, DoctorReportItem{
			ID:      "devices",
			Status:  "warn",
			Summary: "0 online Android devices detected",
			Hint:    hint,
		})
		return checks
	}

	checks = append(checks, DoctorReportItem{
		ID:      "devices",
		Status:  "ok",
		Summary: fmt.Sprintf("%d online Android device(s) detected (%s)", online, strings.Join(onlineSerials, ", ")),
	})

	// 4. ROM-specific guidance on first online device
	if snap, err := m.adb.InspectDevice(ctx, onlineSerials[0]); err == nil {
		brand := strings.ToLower(snap.Brand)
		switch {
		case strings.Contains(brand, "xiaomi") || strings.Contains(brand, "redmi") || strings.Contains(brand, "poco"):
			checks = append(checks, DoctorReportItem{
				ID:      "rom_quirks",
				Status:  "ok",
				Summary: fmt.Sprintf("Detected %s %s (%s, API %d)", snap.Brand, snap.Model, snap.EffectiveOSVersion(), snap.SDKInt),
				Hint:    "MIUI/HyperOS: enable 'USB debugging (Security settings)' in Developer Options for full scrcpy touch injection (aero-android auto-falls back to shell input if disabled).",
			})
		case strings.Contains(brand, "oppo") || strings.Contains(brand, "realme") || strings.Contains(brand, "oneplus"):
			checks = append(checks, DoctorReportItem{
				ID:      "rom_quirks",
				Status:  "ok",
				Summary: fmt.Sprintf("Detected %s %s (%s, API %d)", snap.Brand, snap.Model, snap.EffectiveOSVersion(), snap.SDKInt),
				Hint:    "ColorOS: enable 'Disable permission monitoring' at the bottom of Developer Options for smooth silent APK installs and touch injection.",
			})
		case strings.Contains(brand, "vivo") || strings.Contains(brand, "iqoo"):
			checks = append(checks, DoctorReportItem{
				ID:      "rom_quirks",
				Status:  "ok",
				Summary: fmt.Sprintf("Detected %s %s (%s, API %d)", snap.Brand, snap.Model, snap.EffectiveOSVersion(), snap.SDKInt),
				Hint:    "OriginOS: enable 'USB simulated clicking' in Developer Options if touch injection is blocked.",
			})
		default:
			checks = append(checks, DoctorReportItem{
				ID:      "rom_quirks",
				Status:  "ok",
				Summary: fmt.Sprintf("Detected %s %s (%s, API %d, %dx%d)", snap.Brand, snap.Model, snap.EffectiveOSVersion(), snap.SDKInt, snap.Width, snap.Height),
			})
		}
	}

	return checks
}

// InspectStatus queries active Android control capabilities, device telemetry, and IME/u2 status.
func (m *Manager) InspectStatus(ctx context.Context, serial string) (protocol.AndroidControlStatus, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.AndroidControlStatus{}, err
	}
	snap, err := m.adb.InspectDevice(ctx, ser)
	if err != nil {
		return protocol.AndroidControlStatus{}, err
	}

	imeOut, _ := m.adb.ShellCommandWithTimeout(ctx, ser, "pm path "+adb.AeroTestIMEPackage, 3*time.Second)
	imeOK := strings.Contains(imeOut, "package:")

	u2OK := m.adb.PingU2(ctx, ser)
	m.mu.Lock()
	m.u2Active[ser] = u2OK
	if snap.Width > 0 && snap.Height > 0 {
		m.screenDims[ser] = [2]int{snap.Width, snap.Height}
	}
	m.mu.Unlock()

	uiEngine := "yadb/uiautomator/dumpsys"
	if u2OK {
		uiEngine = protocol.UIDumpSourceAeroU2
	}

	return protocol.AndroidControlStatus{
		Serial:         ser,
		Brand:          snap.Brand,
		Model:          snap.Model,
		OSVersion:      snap.EffectiveOSVersion(),
		SDKInt:         snap.SDKInt,
		ABI:            snap.ABI,
		ConnectionType: snap.EffectiveConnectionType(),
		ScreenEngine:   "scrcpy-v2.7 (60fps H.264 + 48kHz Audio, 4-tier fallback)",
		UITreeEngine:   uiEngine,
		U2Resident:     u2OK,
		IMEInstalled:   imeOK,
		Width:          snap.Width,
		Height:         snap.Height,
		Battery:        snap.Battery,
		BatteryTempC:   snap.BatteryTempC,
		Message:        "Pure-Go ADB Smart Socket + Scrcpy v2.7 + multi-engine UI dump ready.",
	}, nil
}

// Screenshot captures a PNG screenshot directly via `exec-out screencap -p` over pure-Go ADB Smart Socket.
func (m *Manager) Screenshot(ctx context.Context, serial string) ([]byte, string, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, "", err
	}
	sCtx := ctx
	if _, hasDL := ctx.Deadline(); !hasDL {
		var cancel context.CancelFunc
		sCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	conn, err := m.adb.DialDeviceService(sCtx, ser, "exec:screencap -p")
	if err != nil {
		// Fallback to shell screencap -p if exec: is unsupported on very old Android builds.
		conn, err = m.adb.OpenShellStream(sCtx, ser, "screencap -p")
		if err != nil {
			return nil, "", fmt.Errorf("android screenshot on %s: %w", ser, err)
		}
	}
	defer conn.Close()
	if dl, ok := sCtx.Deadline(); ok {
		_ = conn.SetReadDeadline(dl)
	}

	raw, err := io.ReadAll(io.LimitReader(conn, 32<<20))
	if err != nil {
		return nil, "", fmt.Errorf("android screenshot read on %s: %w", ser, err)
	}
	// Strip legacy PTY CRLF mangling if shell fallback was used.
	if idx := bytes.Index(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\r', '\n'}); idx >= 0 {
		raw = bytes.ReplaceAll(raw[idx:], []byte("\r\n"), []byte("\n"))
	}
	pngIdx := bytes.Index(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	if pngIdx < 0 {
		return nil, "", errors.New("android screenshot payload is not a valid PNG image (device may have FLAG_SECURE active)")
	}
	return raw[pngIdx:], "image/png", nil
}

func (m *Manager) cachedScreenDims(ctx context.Context, ser string) (int, int) {
	m.mu.RLock()
	dims, ok := m.screenDims[ser]
	m.mu.RUnlock()
	if ok && dims[0] > 0 && dims[1] > 0 {
		return dims[0], dims[1]
	}
	// Lightweight single-command resolution lookup instead of full 11-command InspectDevice.
	out, err := m.adb.ShellCommandWithTimeout(ctx, ser, "wm size", 2*time.Second)
	if err == nil {
		for _, line := range strings.Split(out, "\n") {
			if idx := strings.IndexByte(line, ':'); idx >= 0 {
				parts := strings.Split(strings.TrimSpace(line[idx+1:]), "x")
				if len(parts) == 2 {
					w, e1 := strconv.Atoi(strings.TrimSpace(parts[0]))
					h, e2 := strconv.Atoi(strings.TrimSpace(parts[1]))
					if e1 == nil && e2 == nil && w > 0 && h > 0 {
						m.mu.Lock()
						m.screenDims[ser] = [2]int{w, h}
						m.mu.Unlock()
						return w, h
					}
				}
			}
		}
	}
	return 0, 0
}

// DumpUI captures the active Android UI hierarchy (preferring zero-install resident aero-u2 when enabled,
// falling back across yadb -> uiautomator dump -> dumpsys activity top), enriches compact `#E1..#En`
// handles & `snapshotId`, and caches the snapshot for anti-popup guarding.
func (m *Manager) DumpUI(ctx context.Context, serial string) (protocol.UIHierarchyResult, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	fw, fh := m.cachedScreenDims(ctx, ser)
	tree, _, err := m.adb.DumpUIHierarchyDualEngine(ctx, ser, fw, fh)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	if tree.DumpSource == protocol.UIDumpSourceAeroU2 {
		m.mu.Lock()
		m.u2Active[ser] = true
		m.mu.Unlock()
	}
	if tree.SnapshotID == "" || len(tree.CompactElements) == 0 {
		adb.EnrichCompactSnapshot(&tree)
	}
	m.mu.Lock()
	m.snapshots[ser] = tree
	if tree.Width > 0 && tree.Height > 0 {
		m.screenDims[ser] = [2]int{tree.Width, tree.Height}
	}
	m.mu.Unlock()
	return tree, nil
}

// ResolveElementRef resolves `#E1` against the latest Android snapshot, enforcing `expectedSnapshotID`
// whenever provided to prevent mis-taps on sudden system popups.
func (m *Manager) ResolveElementRef(ctx context.Context, serial, ref, expectedSnapshotID string) (string, protocol.CompactUIElement, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return "", protocol.CompactUIElement{}, err
	}
	normRef := normalizeCompactRef(ref)
	if normRef == "" {
		return "", protocol.CompactUIElement{}, fmt.Errorf("invalid compact element ref %q (expected #E1..#En)", ref)
	}

	m.mu.RLock()
	snap, ok := m.snapshots[ser]
	m.mu.RUnlock()

	if expectedSnapshotID != "" {
		fresh, dumpErr := m.DumpUI(ctx, ser)
		if dumpErr != nil {
			return "", protocol.CompactUIElement{}, dumpErr
		}
		if fresh.SnapshotID != strings.TrimSpace(expectedSnapshotID) {
			return "", protocol.CompactUIElement{}, fmt.Errorf("%w: screen changed (expected %s, current %s); re-run ui-tree/dump_ui_hierarchy to inspect new dialog or page",
				protocol.ErrStaleSnapshot, expectedSnapshotID, fresh.SnapshotID)
		}
		snap = fresh
		ok = true
	} else if !ok {
		fresh, dumpErr := m.DumpUI(ctx, ser)
		if dumpErr != nil {
			return "", protocol.CompactUIElement{}, dumpErr
		}
		snap = fresh
		ok = true
	}

	if ok {
		for _, el := range snap.CompactElements {
			if strings.EqualFold(el.Ref, normRef) {
				return ser, el, nil
			}
		}
	}
	return "", protocol.CompactUIElement{}, fmt.Errorf("element ref %s not found in current snapshot %s", normRef, snap.SnapshotID)
}

// TapRef taps compact element ref `#E1` with optional `expectedSnapshotID` anti-popup guard.
func (m *Manager) TapRef(ctx context.Context, serial, ref, expectedSnapshotID string) (protocol.CompactUIElement, error) {
	ser, el, err := m.ResolveElementRef(ctx, serial, ref, expectedSnapshotID)
	if err != nil {
		return protocol.CompactUIElement{}, err
	}
	_, err = m.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial: ser,
		Action: protocol.AutomationActionTap,
		X:      el.CenterX,
		Y:      el.CenterY,
	})
	return el, err
}

// InputRef focuses compact element ref `#E1` (if provided) and inputs arbitrary UTF-8 / CJK text
// (using AeroTestIME when non-ASCII, or fast `input text` for plain ASCII).
func (m *Manager) InputRef(ctx context.Context, serial, ref, expectedSnapshotID, text string) error {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ref) != "" {
		_, el, rErr := m.ResolveElementRef(ctx, ser, ref, expectedSnapshotID)
		if rErr != nil {
			return rErr
		}
		_, _ = m.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial: ser,
			Action: protocol.AutomationActionTap,
			X:      el.CenterX,
			Y:      el.CenterY,
		})
	}
	_, err = m.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial: ser,
		Action: protocol.AutomationActionInputText,
		Text:   text,
	})
	return err
}

// ExecuteAction runs one atomic Android UI interaction via ADB shell / AeroTestIME.
func (m *Manager) ExecuteAction(ctx context.Context, pl protocol.AutomationActionPayload) (protocol.AutomationActionResult, error) {
	ser, err := m.ResolveSerial(ctx, pl.Serial)
	if err != nil {
		return protocol.AutomationActionResult{}, err
	}

	switch strings.TrimSpace(pl.Action) {
	case protocol.AutomationActionTap:
		if _, err := m.adb.ShellCommand(ctx, ser, fmt.Sprintf("input tap %d %d", pl.X, pl.Y)); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("tapped (%d, %d)", pl.X, pl.Y)}, nil

	case protocol.AutomationActionDoubleTap:
		cmd := fmt.Sprintf("input tap %d %d && input tap %d %d", pl.X, pl.Y, pl.X, pl.Y)
		if _, err := m.adb.ShellCommand(ctx, ser, cmd); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("double-tapped (%d, %d)", pl.X, pl.Y)}, nil

	case protocol.AutomationActionLongPress:
		dur := pl.DurationMs
		if dur <= 0 {
			dur = 900
		}
		cmd := fmt.Sprintf("input swipe %d %d %d %d %d", pl.X, pl.Y, pl.X, pl.Y, dur)
		if _, err := m.adb.ShellCommand(ctx, ser, cmd); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("long-pressed (%d, %d) %dms", pl.X, pl.Y, dur)}, nil

	case protocol.AutomationActionSwipe:
		dur := pl.DurationMs
		if dur <= 0 {
			dur = 300
		}
		cmd := fmt.Sprintf("input swipe %d %d %d %d %d", pl.X, pl.Y, pl.EndX, pl.EndY, dur)
		if _, err := m.adb.ShellCommand(ctx, ser, cmd); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("swiped (%d,%d)->(%d,%d)", pl.X, pl.Y, pl.EndX, pl.EndY)}, nil

	case protocol.AutomationActionInputText:
		if err := m.inputUTF8Text(ctx, ser, pl.Text); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: "text input sent"}, nil

	case protocol.AutomationActionClearText:
		curIME, _ := m.adb.ShellCommandWithTimeout(ctx, ser, "settings get secure default_input_method", 2*time.Second)
		if adb.IsAeroTestIME(curIME) {
			if _, err := m.adb.ShellCommand(ctx, ser, adb.BuildAeroTestIMEClearCmd()); err == nil {
				return protocol.AutomationActionResult{Message: "cleared text"}, nil
			}
		}
		// Select-all + delete fallback works even when AeroTestIME is not active.
		_, _ = m.adb.ShellCommand(ctx, ser, "input keyevent 123 && input keyevent --longpress 67")
		return protocol.AutomationActionResult{Message: "cleared text"}, nil

	case protocol.AutomationActionKeyEvent:
		if _, err := m.adb.ShellCommand(ctx, ser, fmt.Sprintf("input keyevent %d", pl.KeyCode)); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("keyevent %d", pl.KeyCode)}, nil

	case protocol.AutomationActionLock:
		if _, err := m.adb.ShellCommand(ctx, ser, "input keyevent 223"); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: "screen locked"}, nil

	case protocol.AutomationActionUnlock:
		_, _ = m.adb.ShellCommand(ctx, ser, "input keyevent 224 && wm dismiss-keyguard")
		return protocol.AutomationActionResult{Message: "screen unlocked"}, nil

	case protocol.AutomationActionScreenshot:
		raw, _, sErr := m.Screenshot(ctx, ser)
		if sErr != nil {
			return protocol.AutomationActionResult{}, sErr
		}
		return protocol.AutomationActionResult{
			ScreenshotBase64: base64.StdEncoding.EncodeToString(raw),
			Message:          "captured screenshot",
		}, nil

	default:
		return protocol.AutomationActionResult{}, fmt.Errorf("unsupported action %q", pl.Action)
	}
}

func (m *Manager) inputUTF8Text(ctx context.Context, serial, text string) error {
	if text == "" {
		return nil
	}
	if isSimpleASCIIInput(text) {
		escaped := strings.ReplaceAll(text, " ", "%s")
		_, err := m.adb.ShellCommand(ctx, serial, "input text '"+escaped+"'")
		return err
	}
	// Non-ASCII / Chinese / Emoji: ensure embedded AeroTestIME is installed and active before broadcasting.
	curIME, _ := m.adb.ShellCommandWithTimeout(ctx, serial, "settings get secure default_input_method", 2*time.Second)
	if adb.IsAeroTestIME(curIME) {
		return adb.SendTextViaAeroTestIME(ctx, m.adb, serial, text)
	}
	imeAPK, err := m.deps.ResolveAeroTestIME()
	if err != nil {
		return fmt.Errorf("android UTF-8 input requires AeroTestIME: %w", err)
	}
	prevIME, actErr := adb.ActivateAeroTestIME(ctx, m.adb, imeAPK, serial)
	if actErr != nil {
		return fmt.Errorf("android UTF-8 input failed to activate AeroTestIME: %w", actErr)
	}
	bErr := adb.SendTextViaAeroTestIME(ctx, m.adb, serial, text)
	// Allow InputConnection.commitText to flush before switching back to the user's keyboard.
	select {
	case <-ctx.Done():
	case <-time.After(150 * time.Millisecond):
	}
	restoreCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	adb.RestoreIME(restoreCtx, m.adb, serial, prevIME)
	cancel()
	return bErr
}

// PressNamedKey translates readable Android key names to standard Android keycodes.
func (m *Manager) PressNamedKey(ctx context.Context, serial, keyName string) error {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	var code int
	switch strings.ToLower(strings.TrimSpace(keyName)) {
	case "home":
		code = 3
	case "back":
		code = 4
	case "recents", "app_switch", "overview":
		code = 187
	case "power":
		code = 26
	case "lock", "sleep":
		code = 223
	case "wake", "wakeup":
		code = 224
	case "volume_up", "vol_up":
		code = 24
	case "volume_down", "vol_down":
		code = 25
	case "mute", "volume_mute":
		code = 164
	case "enter", "return":
		code = 66
	case "delete", "backspace", "del":
		code = 67
	case "tab":
		code = 61
	case "escape", "esc":
		code = 111
	default:
		parsed, pErr := strconv.Atoi(strings.TrimSpace(keyName))
		if pErr != nil {
			return fmt.Errorf("unsupported Android key %q", keyName)
		}
		code = parsed
	}
	_, err = m.adb.ShellCommand(ctx, ser, fmt.Sprintf("input keyevent %d", code))
	return err
}

// StartStream starts a 60fps H.264 + 48kHz Audio Scrcpy v2.7 session wired to `pipe` (for streampool.Pool).
func (m *Manager) StartStream(
	ctx context.Context,
	serial string,
	quality protocol.QualityConfig,
	pipe protocol.StreamPipe,
	onExit func(error),
) (*scrcpy.Session, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}

	var sdkInt int
	var physW, physH uint16
	if snap, iErr := m.adb.InspectDevice(ctx, ser); iErr == nil {
		sdkInt = snap.SDKInt
		if snap.Width > 0 && snap.Height > 0 {
			physW = uint16(snap.Width)
			physH = uint16(snap.Height)
		}
	}

	var sess *scrcpy.Session
	wrappedExit := func(exitErr error) {
		m.mu.Lock()
		if m.sessions[ser] == sess {
			delete(m.sessions, ser)
		}
		m.mu.Unlock()
		if onExit != nil {
			onExit(exitErr)
		}
	}

	sess, err = scrcpy.StartSession(ctx, scrcpy.SessionConfig{
		SessionID:      pipe.SessionID(),
		Serial:         ser,
		SDKInt:         sdkInt,
		DisableAudio:   m.disableAudio,
		PhysicalWidth:  physW,
		PhysicalHeight: physH,
		Quality:        quality,
		ADB:            m.adb,
		Deps:           m.deps,
		Pipe:           pipe,
		OnExit:         wrappedExit,
	})
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.sessions[ser] = sess
	m.mu.Unlock()
	return sess, nil
}

// ListApps enumerates installed Android packages.
func (m *Manager) ListApps(ctx context.Context, serial string, includeSystem bool) ([]protocol.AppPackageInfo, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	return m.adb.ListPackages(ctx, ser, includeSystem)
}

// InstallApp installs a local `.apk` onto `serial` via `pm install -r -t -g`.
func (m *Manager) InstallApp(ctx context.Context, serial, localPath string) error {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.adb.InstallAPK(ctx, ser, localPath)
}

// LaunchApp smartly launches an Android package (scoring primary launcher activity cleanly).
func (m *Manager) LaunchApp(ctx context.Context, serial, pkg string) error {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.adb.LaunchPackage(ctx, ser, pkg)
}

// StopApp force-stops an Android package.
func (m *Manager) StopApp(ctx context.Context, serial, pkg string) error {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.adb.ForceStopPackage(ctx, ser, pkg)
}

// UninstallApp uninstalls an Android package.
func (m *Manager) UninstallApp(ctx context.Context, serial, pkg string) error {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.adb.UninstallPackage(ctx, ser, pkg)
}

// ClearAppData clears an Android package's local app data via `pm clear`.
func (m *Manager) ClearAppData(ctx context.Context, serial, pkg string) error {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.adb.ClearPackageData(ctx, ser, pkg)
}

// DumpLogs retrieves recent `logcat -d` lines (optionally filtered by substring/tag).
func (m *Manager) DumpLogs(ctx context.Context, serial string, maxLines int, filter string) ([]string, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	if maxLines <= 0 {
		maxLines = 150
	}
	cmd := fmt.Sprintf("logcat -d -t %d", maxLines*2)
	out, err := m.adb.ShellCommandWithTimeout(ctx, ser, cmd, 8*time.Second)
	if err != nil {
		return nil, err
	}
	var lines []string
	lowerF := strings.ToLower(strings.TrimSpace(filter))
	for _, rawLine := range strings.Split(out, "\n") {
		l := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(l) == "" {
			continue
		}
		if lowerF != "" && !strings.Contains(strings.ToLower(l), lowerF) {
			continue
		}
		lines = append(lines, l)
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines, nil
}

// ListFiles lists entries in an Android directory via `ls -la`.
func (m *Manager) ListFiles(ctx context.Context, serial, remoteDir string) ([]protocol.DeviceFileEntry, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	dir := strings.TrimSpace(remoteDir)
	if dir == "" {
		dir = DefaultRemoteDownloadDir
	}
	cleaned := path.Clean(dir)
	if !strings.HasPrefix(cleaned, "/") || strings.Contains(dir, "..") || strings.ContainsAny(dir, "\x00\r\n") {
		return nil, fmt.Errorf("android list files: invalid remote path %q", remoteDir)
	}
	out, err := m.adb.ShellCommand(ctx, ser, "ls -la '"+strings.ReplaceAll(cleaned, "'", `'\''`)+"'")
	if err != nil {
		return nil, err
	}
	return parsePOSIXLSOutput(cleaned, out), nil
}

// PushFile pushes a local file onto the Android device over pure-Go ADB SYNC.
func (m *Manager) PushFile(ctx context.Context, serial, localPath, targetDir string) (protocol.FilePushResult, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.FilePushResult{}, err
	}
	abs, err := filepath.Abs(strings.TrimSpace(localPath))
	if err != nil {
		return protocol.FilePushResult{}, err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return protocol.FilePushResult{}, fmt.Errorf("android push file: invalid local file %q", localPath)
	}
	dir := strings.TrimSpace(targetDir)
	if dir == "" {
		dir = DefaultRemoteDownloadDir
	}
	cleanedDir := path.Clean(dir)
	if !strings.HasPrefix(cleanedDir, "/") || strings.Contains(dir, "..") {
		return protocol.FilePushResult{}, fmt.Errorf("android push file: invalid remote dir %q", targetDir)
	}
	remotePath := path.Join(cleanedDir, filepath.Base(abs))
	if err := m.adb.PushFile(ctx, ser, abs, remotePath, 0o644); err != nil {
		return protocol.FilePushResult{}, err
	}
	return protocol.FilePushResult{RemotePath: remotePath, SizeBytes: info.Size()}, nil
}

// PullFile reads a file from the Android device over binary-safe pure-Go ADB `sync:` RECV (capped at 20 MiB).
func (m *Manager) PullFile(ctx context.Context, serial, remotePath string) ([]byte, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	pCtx := ctx
	if _, hasDL := ctx.Deadline(); !hasDL {
		var cancel context.CancelFunc
		pCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	return m.adb.PullFile(pCtx, ser, remotePath, 20<<20)
}

// EnableWirelessADB switches a USB Android device into Wi-Fi TCP/IP ADB mode and connects.
func (m *Manager) EnableWirelessADB(ctx context.Context, serial string, port int) (string, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return "", err
	}
	return m.adb.EnableWirelessADB(ctx, ser, port)
}

// ListWebViews discovers inspectable Android WebView / Chrome CDP targets over pure-Go ADB localabstract.
func (m *Manager) ListWebViews(ctx context.Context, serial string) ([]protocol.WebViewTarget, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	return webview.ListAndroidWebViews(ctx, m.adb, ser)
}

// EvalWebView executes JavaScript inside an Android WebView CDP target (auto-resolving target when omitted).
func (m *Manager) EvalWebView(ctx context.Context, serial, socketName, targetID, expression string) (protocol.WebViewEvalResult, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	sock, tgt, err := m.resolveWebViewTarget(ctx, ser, socketName, targetID)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	return webview.EvaluateJavaScript(ctx, m.adb, ser, sock, tgt, expression)
}

// ExecWebViewCDP executes a structured CDP JSON-RPC command against an Android WebView target.
func (m *Manager) ExecWebViewCDP(ctx context.Context, serial, socketName, targetID, method string, params json.RawMessage, preEnable []string) (protocol.WebViewCDPCommandResult, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	sock, tgt, err := m.resolveWebViewTarget(ctx, ser, socketName, targetID)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	return webview.ExecuteAndroidCDPCommand(ctx, m.adb, ser, sock, tgt, method, params, preEnable)
}

// GetToasts returns buffered Toast events captured by the resident zero-install `aero-u2` agent.
func (m *Manager) GetToasts(ctx context.Context, serial string) ([]protocol.AndroidToastEvent, error) {
	ser, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	return m.adb.GetU2Toasts(ctx, ser)
}

func (m *Manager) resolveWebViewTarget(ctx context.Context, serial, socketName, targetID string) (string, string, error) {
	sock := strings.TrimSpace(socketName)
	tgt := strings.TrimSpace(targetID)
	if sock != "" && tgt != "" {
		return sock, tgt, nil
	}
	list, err := webview.ListAndroidWebViews(ctx, m.adb, serial)
	if err != nil {
		return "", "", err
	}
	if len(list) == 0 {
		return "", "", errors.New("no inspectable Android WebView/Chrome targets found (ensure WebView.setWebContentsDebuggingEnabled(true) is enabled)")
	}
	if tgt == "" {
		return list[0].SocketName, list[0].ID, nil
	}
	for _, item := range list {
		if item.ID == tgt && (sock == "" || item.SocketName == sock) {
			return item.SocketName, item.ID, nil
		}
	}
	return "", "", fmt.Errorf("WebView target %q not found on %s", tgt, serial)
}

func normalizeCompactRef(ref string) string {
	s := strings.TrimSpace(ref)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "@e") || strings.HasPrefix(s, "@E") {
		s = "#E" + s[2:]
	} else if strings.HasPrefix(s, "e") || strings.HasPrefix(s, "E") {
		s = "#E" + s[1:]
	} else if strings.HasPrefix(s, "#e") {
		s = "#E" + s[2:]
	}
	if !strings.HasPrefix(s, "#E") || len(s) < 3 {
		return ""
	}
	if _, err := strconv.Atoi(s[2:]); err != nil {
		return ""
	}
	return s
}

func isSimpleASCIIInput(s string) bool {
	for _, r := range s {
		if r < 0x20 || r > 0x7e || r == '\'' || r == '"' || r == '\\' || r == '$' || r == '`' || r == '&' || r == ';' || r == '|' || r == '<' || r == '>' || r == '(' || r == ')' {
			return false
		}
	}
	return true
}

func parsePOSIXLSOutput(baseDir, raw string) []protocol.DeviceFileEntry {
	var out []protocol.DeviceFileEntry
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "total ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		mode := fields[0]
		if len(mode) < 4 {
			continue
		}
		isDir := strings.HasPrefix(mode, "d")
		var size int64
		var modTime, name string
		if len(fields) >= 8 {
			size, _ = strconv.ParseInt(fields[4], 10, 64)
			modTime = fields[5] + " " + fields[6]
			name = strings.Join(fields[7:], " ")
		} else {
			size, _ = strconv.ParseInt(fields[3], 10, 64)
			name = fields[len(fields)-1]
		}
		if idx := strings.Index(name, " -> "); idx > 0 {
			name = name[:idx]
		}
		if name == "" || name == "." || name == ".." {
			continue
		}
		out = append(out, protocol.DeviceFileEntry{
			Name:      name,
			Path:      path.Join(baseDir, name),
			IsDir:     isDir,
			SizeBytes: size,
			ModTime:   modTime,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	if out == nil {
		out = []protocol.DeviceFileEntry{}
	}
	return out
}
