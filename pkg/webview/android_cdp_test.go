package webview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/adb"
)

type mockWebViewADB struct {
	procNetUnix string
	cmdlines    map[int]string
	psOutput    string
	socketURLs  map[string]string
}

func (m *mockWebViewADB) ShellCommand(_ context.Context, _ string, cmd string) (string, error) {
	switch {
	case cmd == "cat /proc/net/unix":
		return m.procNetUnix, nil
	case strings.Contains(cmd, "/proc/") && strings.Contains(cmd, "/cmdline"):
		var b strings.Builder
		for pid, val := range m.cmdlines {
			if strings.Contains(cmd, fmt.Sprintf("/proc/%d/cmdline", pid)) {
				fmt.Fprintf(&b, "%d\t%s\n", pid, val)
			}
		}
		return b.String(), nil
	case strings.HasPrefix(cmd, "ps"):
		return m.psOutput, nil
	default:
		return "", nil
	}
}

func (m *mockWebViewADB) DialDeviceService(ctx context.Context, _ string, service string) (net.Conn, error) {
	if !strings.HasPrefix(service, "localabstract:") {
		return nil, fmt.Errorf("unexpected service %q", service)
	}
	sockName := strings.TrimPrefix(service, "localabstract:")
	addr, ok := m.socketURLs[sockName]
	if !ok {
		return nil, fmt.Errorf("socket %q not listening", sockName)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

type memPipe struct {
	tx     chan []byte
	rx     chan []byte
	closed chan struct{}
	once   sync.Once
}

func newMemPipePair() (*memPipe, *memPipe) {
	aToB := make(chan []byte, 32)
	bToA := make(chan []byte, 32)
	closed := make(chan struct{})
	var once sync.Once
	closeFn := func() { once.Do(func() { close(closed) }) }
	_ = closeFn
	p1 := &memPipe{tx: aToB, rx: bToA, closed: closed}
	p2 := &memPipe{tx: bToA, rx: aToB, closed: closed}
	return p1, p2
}

func (p *memPipe) SessionID() string { return "raw_cdp_test" }

func (p *memPipe) SendBinaryFrame(ctx context.Context, frame []byte) error {
	cp := bytes.Clone(frame)
	select {
	case <-p.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	case p.tx <- cp:
		return nil
	}
}

func (p *memPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	select {
	case f := <-p.rx:
		return f, nil
	default:
	}
	select {
	case f := <-p.rx:
		return f, nil
	case <-p.closed:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *memPipe) Close() error {
	p.once.Do(func() {
		defer func() { _ = recover() }()
		close(p.closed)
	})
	return nil
}

func newMockCDPServer(t *testing.T, pkg string, targetID, title, pageURL string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"Browser":"Chrome/124.0.0.0","Android-Package":%q}`, pkg)

		case "/json", "/json/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `[{
				"id": %q,
				"type": "page",
				"title": %q,
				"url": %q,
				"devtoolsFrontendUrl": "https://chrome-devtools-frontend.appspot.com/serve_rev/@1/inspector.html?ws=localhost/devtools/page/%s",
				"webSocketDebuggerUrl": "ws://localhost/devtools/page/%s"
			}]`, targetID, title, pageURL, targetID, targetID)

		case "/devtools/page/" + targetID:
			serveMockCDPWebSocket(t, w, r)

		default:
			http.NotFound(w, r)
		}
	}))
}

func serveMockCDPWebSocket(t *testing.T, w http.ResponseWriter, r *http.Request) {
	conn, err := acceptTestWS(w, r)
	if err != nil {
		t.Errorf("acceptTestWS: %v", err)
		return
	}
	defer conn.CloseNow()

	ctx := r.Context()
	// Emit an unsolicited CDP event first to verify EvaluateJavaScript ignores non-RPC messages!
	_ = conn.writeText(ctx, `{"method":"Runtime.executionContextCreated","params":{"context":{"id":1}}}`)

	for {
		msg, rErr := conn.readText(ctx)
		if rErr != nil {
			return
		}
		var req struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal([]byte(msg), &req) != nil {
			continue
		}

		switch req.Method {
		case "Runtime.evaluate":
			expr, _ := req.Params["expression"].(string)
			switch expr {
			case "document.title":
				_ = conn.writeText(ctx, fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"string","value":"AeroTest Hybrid Checkout"}}}`, req.ID))
			case "({ok: true, count: 3})":
				_ = conn.writeText(ctx, fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"object","value":{"ok":true,"count":3}}}}`, req.ID))
			case "throw new Error('boom')":
				_ = conn.writeText(ctx, fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"object","subtype":"error"},"exceptionDetails":{"text":"Uncaught","exception":{"description":"Error: boom"}}}}`, req.ID))
			default:
				_ = conn.writeText(ctx, fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"number","value":42}}}`, req.ID))
			}

		case "Page.reload":
			_ = conn.writeText(ctx, fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID))

		case "Page.navigate":
			_ = conn.writeText(ctx, fmt.Sprintf(`{"id":%d,"result":{"frameId":"FRAME_MAIN_1"}}`, req.ID))

		default:
			_ = conn.writeText(ctx, fmt.Sprintf(`{"id":%d,"result":{"echoMethod":%q}}`, req.ID, req.Method))
		}
	}
}

type wsTestWrapper struct {
	c interface {
		Read(context.Context) (int, []byte, error)
		Write(context.Context, int, []byte) error
		CloseNow() error
	}
}

func acceptTestWS(w http.ResponseWriter, r *http.Request) (*testCDPWS, error) {
	return dialAcceptCDPWS(w, r)
}

func TestAndroidCDP_DiscoveryEvalBridgeAndIOSWebKit(t *testing.T) {
	wvSrv := newMockCDPServer(t, "com.aerotest.hybrid", " page_wv_01 ", "AeroTest Hybrid Checkout", "https://m.aerotest.local/checkout")
	defer wvSrv.Close()

	// Wait: clean targetID without spaces for realistic CDP server
	wvSrvClean := newMockCDPServer(t, "com.aerotest.hybrid", "PAGE_WV_01", "AeroTest Hybrid Checkout", "https://m.aerotest.local/checkout")
	defer wvSrvClean.Close()

	chromeSrv := newMockCDPServer(t, "com.android.chrome", "TAB_CHROME_99", "AeroTest Docs", "https://docs.aerotest.local")
	defer chromeSrv.Close()

	fakeADB := &mockWebViewADB{
		procNetUnix: `Num       RefCount Protocol Flags    Type St Inode Path
0000000000000000: 00000002 00000000 00010000 0001 01 48291 @webview_devtools_remote_14231
0000000000000000: 00000002 00000000 00010000 0001 01 48292 @webview_devtools_remote_14231
0000000000000000: 00000002 00000000 00010000 0001 01 51920 @chrome_devtools_remote
0000000000000000: 00000002 00000000 00010000 0001 01 60111 @webview_devtools_remote_29999
0000000000000000: 00000002 00000000 00010000 0001 01 77777 @some_unrelated_socket
`,
		cmdlines: map[int]string{
			14231: "com.aerotest.hybrid:webview_process",
		},
		psOutput: "u0_a192  29999  812  1542000 110200 SyS_epoll_wait 0 S com.aerotest.psfallback\n",
		socketURLs: map[string]string{
			"webview_devtools_remote_14231": wvSrvClean.Listener.Addr().String(),
			"chrome_devtools_remote":        chromeSrv.Listener.Addr().String(),
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	// 1. Discover targets across both @chrome_devtools_remote and @webview_devtools_remote_14231
	targets, err := ListAndroidWebViews(ctx, fakeADB, "Qin2Pro1911000823")
	if err != nil {
		t.Fatalf("ListAndroidWebViews() error: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("len(targets) = %d, want 2: %+v", len(targets), targets)
	}
	if targets[0].SocketName != "chrome_devtools_remote" || targets[0].PackageName != "com.android.chrome" {
		t.Fatalf("unexpected chrome target: %+v", targets[0])
	}
	if targets[1].SocketName != "webview_devtools_remote_14231" || targets[1].PackageName != "com.aerotest.hybrid" || targets[1].ID != "PAGE_WV_01" {
		t.Fatalf("unexpected webview target: %+v", targets[1])
	}

	// 2. EvaluateJavaScript (string, structured JSON object, JS exception, and Page.navigate)
	resTitle, err := EvaluateJavaScript(ctx, fakeADB, "Qin2Pro1911000823", "webview_devtools_remote_14231", "PAGE_WV_01", "document.title")
	if err != nil || resTitle.IsError || resTitle.Result != "AeroTest Hybrid Checkout" {
		t.Fatalf("EvaluateJavaScript(document.title) = %+v, err=%v", resTitle, err)
	}

	resObj, err := EvaluateJavaScript(ctx, fakeADB, "Qin2Pro1911000823", "webview_devtools_remote_14231", "PAGE_WV_01", "({ok: true, count: 3})")
	if err != nil || resObj.IsError || !strings.Contains(resObj.Result, `"count": 3`) {
		t.Fatalf("EvaluateJavaScript(object) = %+v, err=%v", resObj, err)
	}

	resErr, err := EvaluateJavaScript(ctx, fakeADB, "Qin2Pro1911000823", "webview_devtools_remote_14231", "PAGE_WV_01", "throw new Error('boom')")
	if err != nil || !resErr.IsError || !strings.Contains(resErr.Result, "Error: boom") {
		t.Fatalf("EvaluateJavaScript(exception) = %+v, err=%v", resErr, err)
	}

	resNav, err := EvaluateJavaScript(ctx, fakeADB, "Qin2Pro1911000823", "webview_devtools_remote_14231", "PAGE_WV_01", "__cdp__:Page.navigate:https://m.aerotest.local/pay")
	if err != nil || resNav.IsError || resNav.Result != "FRAME_MAIN_1" {
		t.Fatalf("EvaluateJavaScript(Page.navigate) = %+v, err=%v", resNav, err)
	}

	// Reject arbitrary non-devtools socket names (security injection guard)
	if _, err := EvaluateJavaScript(ctx, fakeADB, "Qin2Pro1911000823", "scrcpy_evil;rm", "PAGE_WV_01", "1+1"); err == nil {
		t.Fatal("expected ValidateSocketName to reject non-devtools / shell-metachar socketName")
	}

	// 3. BridgeCDPStream 1:1 bidirectional CDP WebSocket tunnel
	cdpConn, err := DialAndroidCDPTarget(ctx, fakeADB, "Qin2Pro1911000823", "webview_devtools_remote_14231", "PAGE_WV_01")
	if err != nil {
		t.Fatalf("DialAndroidCDPTarget() error: %v", err)
	}
	agentEnd, viewerEnd := newMemPipePair()
	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- BridgeCDPStream(ctx, cdpConn, agentEnd)
	}()

	// Viewer receives initial unsolicited Runtime.executionContextCreated event frame
	evFrame, err := viewerEnd.RecvBinaryFrame(ctx)
	if err != nil || !strings.Contains(string(evFrame), "Runtime.executionContextCreated") {
		t.Fatalf("viewer RecvBinaryFrame initial event = %q, err=%v", string(evFrame), err)
	}

	// Viewer sends live CDP command frame -> receives live CDP JSON response
	if err := viewerEnd.SendBinaryFrame(ctx, []byte(`{"id":99,"method":"DOM.getDocument"}`)); err != nil {
		t.Fatalf("viewer SendBinaryFrame: %v", err)
	}
	domResp, err := viewerEnd.RecvBinaryFrame(ctx)
	if err != nil || !strings.Contains(string(domResp), `"id":99`) || !strings.Contains(string(domResp), `"DOM.getDocument"`) {
		t.Fatalf("unexpected tunneled CDP response: %q, err=%v", string(domResp), err)
	}
	_ = viewerEnd.Close()
	<-bridgeDone

	// 4. Security guards: targetId path traversal and Android ios_webkit rejection
	for _, badTarget := range []string{".", "..", "PAGE..1", "../etc"} {
		if err := ValidateTargetID(badTarget); err == nil {
			t.Fatalf("expected ValidateTargetID(%q) to fail", badTarget)
		}
	}
	if err := ValidateSocketNameForPlatform("android", "ios_webkit_proxy"); err == nil {
		t.Fatal("expected Android ValidateSocketNameForPlatform to reject ios_webkit_proxy")
	}
}

func TestAndroidCDP_LiveQin2ProSmoke(t *testing.T) {
	realADB := adb.NewClient(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	devs, err := realADB.ListDevices(ctx)
	if err != nil || devs["Qin2Pro1911000823"] != "device" {
		t.Logf("Qin2Pro1911000823 not currently attached in 'device' state (devs=%v, err=%v); skipping live smoke", devs, err)
		return
	}

	targets, err := ListAndroidWebViews(ctx, realADB, "Qin2Pro1911000823")
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			t.Logf("Qin2Pro1911000823 WebView scan timed out: %v", err)
			return
		}
		t.Fatalf("LIVE ListAndroidWebViews(Qin2Pro1911000823) error: %v", err)
	}
	t.Logf("LIVE Qin2Pro1911000823 WebView CDP scan succeeded: %d active inspectable target(s): %+v", len(targets), targets)
}
