package adb

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestU2Client_FastDumpAndToastsOverLocalAbstract(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"version":"0.2.0","pid":999,"connected":true}`))
	})
	mux.HandleFunc("/dump", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("waitIdle") != "0" {
			t.Errorf("expected waitIdle=0, got %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><hierarchy rotation="0"><node index="0" text="Checkout" resource-id="com.demo:id/pay_btn" class="android.widget.Button" package="com.demo" content-desc="" checkable="false" checked="false" clickable="true" enabled="true" focusable="true" scrollable="false" selected="false" bounds="[100,1800][980,1940]" /></hierarchy>`))
	})
	mux.HandleFunc("/toasts", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"packageName":"com.demo","text":"Order submitted","timestampMs":1700000000000}]`))
	})

	u2Ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen u2: %v", err)
	}
	u2Srv := &http.Server{Handler: mux}
	go func() { _ = u2Srv.Serve(u2Ln) }()
	defer u2Srv.Close()

	// Build mock ADB 5037 server that bridges `localabstract:aero_u2` to u2Ln
	adbLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen adb: %v", err)
	}
	defer adbLn.Close()
	go func() {
		for {
			conn, aErr := adbLn.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					var lenHex [4]byte
					if _, err := readFullTimeout(c, lenHex[:], 2*time.Second); err != nil {
						return
					}
					var n int
					_, _ = fmt.Sscanf(string(lenHex[:]), "%04x", &n)
					buf := make([]byte, n)
					if _, err := readFullTimeout(c, buf, 2*time.Second); err != nil {
						return
					}
					cmd := string(buf)
					switch {
					case strings.HasPrefix(cmd, "host:transport:"):
						_, _ = c.Write([]byte("OKAY"))
					case cmd == "localabstract:aero_u2":
						_, _ = c.Write([]byte("OKAY"))
						up, dErr := net.Dial("tcp", u2Ln.Addr().String())
						if dErr != nil {
							return
						}
						defer up.Close()
						done := make(chan struct{}, 2)
						go func() { _, _ = copyBuf(up, c); done <- struct{}{} }()
						go func() { _, _ = copyBuf(c, up); done <- struct{}{} }()
						<-done
						return
					default:
						_, _ = c.Write([]byte("FAIL0004noop"))
						return
					}
				}
			}(conn)
		}
	}()

	client := NewClientWithConfig(Config{Addr: adbLn.Addr().String()})
	ctx := context.Background()

	if !client.PingU2(ctx, "MOCK_DEV_1") {
		t.Fatal("expected PingU2 to succeed over localabstract:aero_u2")
	}

	tree, mode, err := client.DumpUIHierarchyDualEngine(ctx, "MOCK_DEV_1", 1080, 2400)
	if err != nil {
		t.Fatalf("DumpUIHierarchyDualEngine: %v", err)
	}
	if mode != "aero_u2" || tree.DumpSource != "aero_u2" {
		t.Fatalf("expected aero_u2 engine, got mode=%q source=%q", mode, tree.DumpSource)
	}
	if len(tree.CompactElements) != 1 || tree.CompactElements[0].Ref != "#E1" || tree.CompactElements[0].Text != "Checkout" {
		t.Fatalf("unexpected compact elements: %+v", tree.CompactElements)
	}

	toasts, err := client.GetU2Toasts(ctx, "MOCK_DEV_1")
	if err != nil || len(toasts) != 1 || toasts[0].Text != "Order submitted" {
		t.Fatalf("unexpected toasts: %+v err=%v", toasts, err)
	}
}

func readFullTimeout(c net.Conn, b []byte, d time.Duration) (int, error) {
	_ = c.SetReadDeadline(time.Now().Add(d))
	total := 0
	for total < len(b) {
		n, err := c.Read(b[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func copyBuf(dst, src net.Conn) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, rErr := src.Read(buf)
		if n > 0 {
			wn, wErr := dst.Write(buf[:n])
			total += int64(wn)
			if wErr != nil {
				return total, wErr
			}
		}
		if rErr != nil {
			return total, rErr
		}
	}
}
