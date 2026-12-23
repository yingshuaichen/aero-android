package adb

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
)

func TestAeroTestIMECommandBuildersAndRestoreRules(t *testing.T) {
	cmd := BuildAeroTestIMEInputCmd("你好 AeroTest 🚀")
	if !strings.HasPrefix(cmd, "am broadcast -a dev.aerotest.ime.INPUT_B64 --es text '") {
		t.Fatalf("unexpected INPUT_B64 cmd: %q", cmd)
	}
	if clearCmd := BuildAeroTestIMEClearCmd(); clearCmd != "am broadcast -a dev.aerotest.ime.CLEAR_TEXT" {
		t.Fatalf("unexpected CLEAR_TEXT cmd: %q", clearCmd)
	}
	clipCmd := BuildAeroTestIMEClipboardCmd("token-123", true)
	if !strings.Contains(clipCmd, "dev.aerotest.ime.CLIPBOARD_SET") || !strings.Contains(clipCmd, "--ez paste true") {
		t.Fatalf("unexpected CLIPBOARD_SET cmd: %q", clipCmd)
	}
	if !IsAeroTestIME("dev.aerotest.ime/.AeroTestIMEService") {
		t.Fatal("expected IsAeroTestIME to match AeroTestIMEComponent")
	}
	if ShouldRestoreIME("dev.aerotest.ime/.AeroTestIMEService") {
		t.Fatal("must not restore AeroTestIME itself")
	}
	if ShouldRestoreIME("org.cloud.sonic.android/.keyboard.SonicKeyboard") {
		t.Fatal("must not restore leftover SonicKeyboard")
	}
	if !ShouldRestoreIME("com.android.inputmethod.latin/.LatinIME") {
		t.Fatal("expected LatinIME to be eligible for restore")
	}
}

type fakeIMETransport struct {
	mu      sync.Mutex
	calls   []string
	handler func(cmd string) string
}

func (f *fakeIMETransport) PushFile(_ context.Context, _, _, _ string, _ uint32) error {
	return nil
}

func (f *fakeIMETransport) OpenShellStream(_ context.Context, _, cmd string) (net.Conn, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cmd)
	h := f.handler
	f.mu.Unlock()

	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		if h != nil {
			if out := h(cmd); out != "" {
				_, _ = c2.Write([]byte(out))
			}
		}
	}()
	return c1, nil
}

func (f *fakeIMETransport) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]string, len(f.calls))
	copy(cp, f.calls)
	return cp
}

func TestEnsureAndActivateAeroTestIME_AntiFreezeAndVerifyRetry(t *testing.T) {
	t.Run("anti-freeze whitelist and verify succeeds on retry", func(t *testing.T) {
		var mu sync.Mutex
		setCount := 0
		curIME := "com.sohu.inputmethod.sogou/.SogouIME"

		tr := &fakeIMETransport{
			handler: func(cmd string) string {
				mu.Lock()
				defer mu.Unlock()
				switch cmd {
				case "settings get secure default_input_method":
					return curIME + "\n"
				case "pm path " + AeroTestIMEPackage:
					return "package:/data/app/dev.aerotest.ime/base.apk\n"
				case "ime enable " + AeroTestIMEComponent:
					return "Input method dev.aerotest.ime/.AeroTestIMEService: now enabled\n"
				case "ime set " + AeroTestIMEComponent:
					setCount++
					if setCount == 2 {
						curIME = AeroTestIMEComponent
					}
					return "Input method dev.aerotest.ime/.AeroTestIMEService selected\n"
				default:
					return ""
				}
			},
		}

		prev, err := ActivateAeroTestIME(context.Background(), tr, "", "dev1")
		if err != nil {
			t.Fatalf("ActivateAeroTestIME() error: %v", err)
		}
		if prev != "com.sohu.inputmethod.sogou/.SogouIME" {
			t.Fatalf("prevIME = %q, want SogouIME", prev)
		}

		joined := strings.Join(tr.Calls(), "\n")
		if !strings.Contains(joined, "appops set dev.aerotest.ime RUN_IN_BACKGROUND allow") {
			t.Fatalf("expected appops RUN_IN_BACKGROUND allow call, got: %v", tr.Calls())
		}
		if !strings.Contains(joined, "dumpsys deviceidle whitelist +dev.aerotest.ime") {
			t.Fatalf("expected deviceidle whitelist call, got: %v", tr.Calls())
		}
		mu.Lock()
		gotSets := setCount
		mu.Unlock()
		if gotSets != 2 {
			t.Fatalf("expected 1 short retry on ime set (total 2), got %d", gotSets)
		}
	})

	t.Run("verify failure after retry returns error", func(t *testing.T) {
		tr := &fakeIMETransport{
			handler: func(cmd string) string {
				switch cmd {
				case "settings get secure default_input_method":
					return "com.miui.ime/.MiuiIME\n"
				case "pm path " + AeroTestIMEPackage:
					return "package:/data/app/dev.aerotest.ime/base.apk\n"
				case "ime enable " + AeroTestIMEComponent:
					return "now enabled\n"
				case "ime set " + AeroTestIMEComponent:
					return "Input method selected\n"
				default:
					return ""
				}
			},
		}

		_, err := ActivateAeroTestIME(context.Background(), tr, "", "dev1")
		if err == nil || !strings.Contains(err.Error(), "verification failed") {
			t.Fatalf("expected verification failed error, got: %v", err)
		}
	})
}

func TestSendTextViaAeroTestIME_BroadcastValidation(t *testing.T) {
	t.Run("broadcast completed succeeds", func(t *testing.T) {
		tr := &fakeIMETransport{
			handler: func(cmd string) string {
				return "Broadcasting: Intent { act=dev.aerotest.ime.INPUT_B64 }\nBroadcast completed: result=0\n"
			},
		}
		if err := SendTextViaAeroTestIME(context.Background(), tr, "dev1", "你好世界"); err != nil {
			t.Fatalf("SendTextViaAeroTestIME() error: %v", err)
		}
	})

	t.Run("permission denial fails", func(t *testing.T) {
		tr := &fakeIMETransport{
			handler: func(cmd string) string {
				return "SecurityException: Permission Denial: broadcasting Intent\nBroadcast completed: result=0\n"
			},
		}
		err := SendTextViaAeroTestIME(context.Background(), tr, "dev1", "你好世界")
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "denied") {
			t.Fatalf("expected permission denial error, got: %v", err)
		}
	})

	t.Run("missing broadcast completed fails", func(t *testing.T) {
		tr := &fakeIMETransport{
			handler: func(cmd string) string {
				return "Error: activity manager not running\n"
			},
		}
		err := SendTextViaAeroTestIME(context.Background(), tr, "dev1", "你好世界")
		if err == nil || !strings.Contains(err.Error(), "did not complete") {
			t.Fatalf("expected broadcast incomplete error, got: %v", err)
		}
	})
}
