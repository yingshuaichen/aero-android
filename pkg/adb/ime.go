package adb

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

const (
	// AeroTestIMEPackage is the package ID of AeroTest's self-authored lightweight Android input method.
	AeroTestIMEPackage = "dev.aerotest.ime"
	// AeroTestIMEComponent is the IME service identifier registered with Android InputMethodManagerService.
	AeroTestIMEComponent = "dev.aerotest.ime/.AeroTestIMEService"

	aeroTestIMEActionInputB64     = "dev.aerotest.ime.INPUT_B64"
	aeroTestIMEActionClearText    = "dev.aerotest.ime.CLEAR_TEXT"
	aeroTestIMEActionKeyAction    = "dev.aerotest.ime.KEY_ACTION"
	aeroTestIMEActionClipboardSet = "dev.aerotest.ime.CLIPBOARD_SET"
	aeroTestIMEActionPing         = "dev.aerotest.ime.PING"
	aeroTestIMERemoteAPKPath      = "/data/local/tmp/aerotest-ime.apk"
)

// IMETransport is the minimal ADB subset required to install, activate, and restore AeroTestIME.
type IMETransport interface {
	PushFile(ctx context.Context, serial, localPath, remotePath string, perm uint32) error
	OpenShellStream(ctx context.Context, serial, cmd string) (net.Conn, error)
}

// IsAeroTestIME returns true when `imeID` identifies AeroTest's self-authored IME.
func IsAeroTestIME(imeID string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(imeID)), AeroTestIMEPackage)
}

// ShouldRestoreIME returns true for real user/system keyboards that should be restored when a session ends.
// Skips AeroTestIME itself and known automation helper keyboards.
func ShouldRestoreIME(imeID string) bool {
	s := strings.TrimSpace(imeID)
	if s == "" || s == "null" || !strings.Contains(s, "/") {
		return false
	}
	low := strings.ToLower(s)
	if strings.Contains(low, AeroTestIMEPackage) || strings.Contains(low, "org.cloud.sonic") {
		return false
	}
	return true
}

// BuildAeroTestIMEInputCmd constructs a shell-safe broadcast command that commits UTF-8 text via AeroTestIME.
func BuildAeroTestIMEInputCmd(text string) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(text))
	return fmt.Sprintf("am broadcast -a %s --es text '%s'", aeroTestIMEActionInputB64, b64)
}

// BuildAeroTestIMEClearCmd constructs a broadcast command that cleanly selects and clears the focused text box.
func BuildAeroTestIMEClearCmd() string {
	return "am broadcast -a " + aeroTestIMEActionClearText
}

// BuildAeroTestIMEClipboardCmd constructs a broadcast command that writes UTF-8 text to Android ClipboardManager.
func BuildAeroTestIMEClipboardCmd(text string, paste bool) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(text))
	return fmt.Sprintf("am broadcast -a %s --es text '%s' --ez paste %t", aeroTestIMEActionClipboardSet, b64, paste)
}

// BuildAeroTestIMEKeyActionCmd constructs a shell-safe broadcast command for IME editor actions
// (enter/search/go/next/done/send/delete). Unrecognized action tokens are rejected.
func BuildAeroTestIMEKeyActionCmd(action string) string {
	clean := strings.TrimSpace(strings.ToLower(action))
	switch clean {
	case "enter", "search", "go", "next", "done", "send", "delete":
		return fmt.Sprintf("am broadcast -a %s --es action '%s'", aeroTestIMEActionKeyAction, clean)
	default:
		return ""
	}
}

// EnsureAeroTestIME verifies that AeroTestIME is installed on `serial` (installing from localAPKPath
// if missing) and applies best-effort Chinese-ROM background keep-alive whitelisting
// (`appops set RUN_IN_BACKGROUND allow` and `dumpsys deviceidle whitelist +dev.aerotest.ime`).
func EnsureAeroTestIME(ctx context.Context, transport IMETransport, localAPKPath, serial string) (freshInstall bool, err error) {
	if transport == nil {
		return false, errors.New("adb ime: transport must not be nil")
	}
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return false, errors.New("adb ime: serial must not be empty")
	}

	// Check installation status via `pm path dev.aerotest.ime`
	pmOut, _ := runIMEShell(ctx, transport, serial, "pm path "+AeroTestIMEPackage, 4*time.Second)
	if !strings.Contains(pmOut, "package:") {
		if strings.TrimSpace(localAPKPath) == "" {
			return false, errors.New("adb ime: aerotest-ime.apk not installed and localAPKPath is empty")
		}
		if pErr := transport.PushFile(ctx, serial, localAPKPath, aeroTestIMERemoteAPKPath, 0o644); pErr != nil {
			return false, fmt.Errorf("adb ime push apk: %w", pErr)
		}
		defer func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = runIMEShell(cleanCtx, transport, serial, "rm -f "+aeroTestIMERemoteAPKPath, 2*time.Second)
			cancel()
		}()

		instOut, instErr := runIMEShell(ctx, transport, serial, "pm install -r "+aeroTestIMERemoteAPKPath, 25*time.Second)
		if instErr != nil || !strings.Contains(instOut, "Success") {
			return false, fmt.Errorf("adb ime pm install failed: %v (%s)", instErr, strings.TrimSpace(instOut))
		}
		freshInstall = true
	}

	// Best-effort anti-freeze whitelisting for Chinese OEM ROMs (MIUI/HyperOS, ColorOS, OriginOS, EMUI).
	_, _ = runIMEShell(ctx, transport, serial, "appops set "+AeroTestIMEPackage+" RUN_IN_BACKGROUND allow", 3*time.Second)
	_, _ = runIMEShell(ctx, transport, serial, "dumpsys deviceidle whitelist +"+AeroTestIMEPackage, 3*time.Second)

	return freshInstall, nil
}

// ActivateAeroTestIME ensures AeroTestIME is installed on `serial`, enables it (retrying briefly
// to tolerate Android PackageManager -> InputMethodManagerService registration latency), selects it,
// verifies the switch via `settings get secure default_input_method` (with up to 1 short retry),
// and returns the device's previous IME identifier so callers can restore it on session end.
func ActivateAeroTestIME(ctx context.Context, transport IMETransport, localAPKPath, serial string) (prevIME string, err error) {
	if transport == nil {
		return "", errors.New("adb ime: transport must not be nil")
	}
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return "", errors.New("adb ime: serial must not be empty")
	}

	curIME, _ := runIMEShell(ctx, transport, serial, "settings get secure default_input_method", 3*time.Second)
	if ShouldRestoreIME(curIME) {
		prevIME = strings.TrimSpace(curIME)
	}

	// Fast path: already installed and active
	if IsAeroTestIME(curIME) {
		_, _ = EnsureAeroTestIME(ctx, transport, localAPKPath, serial)
		return prevIME, nil
	}

	freshInstall, err := EnsureAeroTestIME(ctx, transport, localAPKPath, serial)
	if err != nil {
		return prevIME, err
	}

	// Enable IME with short backoff retries after fresh install so InputMethodManagerService refreshes its registry.
	maxAttempts := 2
	if freshInstall {
		maxAttempts = 5
	}
	var lastEnableOut string
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return prevIME, ctx.Err()
			case <-time.After(350 * time.Millisecond):
			}
		}
		out, _ := runIMEShell(ctx, transport, serial, "ime enable "+AeroTestIMEComponent, 4*time.Second)
		lastEnableOut = out
		low := strings.ToLower(out)
		if strings.Contains(low, "enabled") && !strings.Contains(low, "exception") {
			break
		}
	}

	var lastSetOut, lastVerifyOut string
	for setAttempt := 0; setAttempt < 2; setAttempt++ {
		if setAttempt > 0 {
			select {
			case <-ctx.Done():
				return prevIME, ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		setOut, setErr := runIMEShell(ctx, transport, serial, "ime set "+AeroTestIMEComponent, 4*time.Second)
		lastSetOut = setOut
		if setErr != nil || strings.Contains(strings.ToLower(setOut), "exception") || strings.Contains(strings.ToLower(setOut), "unknown") {
			if setAttempt == 0 {
				continue
			}
			return prevIME, fmt.Errorf("adb ime set failed: %v (enable=%q set=%q)", setErr, strings.TrimSpace(lastEnableOut), strings.TrimSpace(setOut))
		}
		verifyOut, _ := runIMEShell(ctx, transport, serial, "settings get secure default_input_method", 3*time.Second)
		lastVerifyOut = verifyOut
		if IsAeroTestIME(verifyOut) {
			return prevIME, nil
		}
	}

	return prevIME, fmt.Errorf("adb ime set verification failed: default_input_method=%q (enable=%q set=%q)", strings.TrimSpace(lastVerifyOut), strings.TrimSpace(lastEnableOut), strings.TrimSpace(lastSetOut))
}

// SendTextViaAeroTestIME commits UTF-8 text via AeroTestIME's INPUT_B64 broadcast and verifies
// that `am broadcast` completed without a Permission Denial.
func SendTextViaAeroTestIME(ctx context.Context, transport IMETransport, serial, text string) error {
	if transport == nil {
		return errors.New("adb ime send: transport must not be nil")
	}
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb ime send: serial must not be empty")
	}
	cmd := BuildAeroTestIMEInputCmd(text)
	out, err := runIMEShell(ctx, transport, serial, cmd, 5*time.Second)
	if err != nil {
		return fmt.Errorf("adb ime broadcast on %s: %w", serial, err)
	}
	lower := strings.ToLower(out)
	if strings.Contains(lower, "permission denial") {
		return fmt.Errorf("adb ime broadcast on %s denied: %s", serial, strings.TrimSpace(out))
	}
	if !strings.Contains(out, "Broadcast completed") {
		return fmt.Errorf("adb ime broadcast on %s did not complete: %s", serial, strings.TrimSpace(out))
	}
	return nil
}

// RestoreIME restores `prevIME` when a remote session ends (no-op if empty or not a valid user IME).
func RestoreIME(ctx context.Context, transport IMETransport, serial, prevIME string) {
	if transport == nil || !ShouldRestoreIME(prevIME) {
		return
	}
	// Reject any shell metacharacters in prevIME defensively
	for _, r := range prevIME {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '/' || r == '_' || r == '$' || r == '-') {
			return
		}
	}
	_, _ = runIMEShell(ctx, transport, serial, "ime set "+prevIME, 3*time.Second)
}

func runIMEShell(ctx context.Context, transport IMETransport, serial, cmd string, timeout time.Duration) (string, error) {
	cCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, err := transport.OpenShellStream(cCtx, serial, cmd)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	stopWatch := context.AfterFunc(cCtx, func() { _ = conn.Close() })
	defer stopWatch()
	if dl, ok := cCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	raw, rErr := io.ReadAll(io.LimitReader(conn, 16384))
	return strings.TrimSpace(string(raw)), rErr
}
