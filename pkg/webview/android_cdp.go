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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
	"github.com/coder/websocket"
)

const (
	defaultCDPHTTPTimeout = 4 * time.Second
	defaultCDPEvalTimeout = 8 * time.Second
	maxCDPFrameBytes      = 16 << 20 // 16 MiB
)

var (
	safeSocketNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
	safeTargetIDPattern   = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
	trailingPIDPattern    = regexp.MustCompile(`_(\d+)$`)
)

// ADBTransport abstracts the pure-Go ADB Smart Socket operations needed for Android CDP discovery and tunneling.
// *adb.Client satisfies this interface directly.
type ADBTransport interface {
	ShellCommand(ctx context.Context, serial string, cmd string) (string, error)
	DialDeviceService(ctx context.Context, serial string, service string) (net.Conn, error)
}

// ValidateSocketName ensures socketName is a valid DevTools abstract socket identifier (or iOS WebKit proxy tag)
// and blocks command/service/path injection.
func ValidateSocketName(socketName string) error {
	s := strings.TrimSpace(socketName)
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") || !safeSocketNamePattern.MatchString(s) {
		return fmt.Errorf("webview: invalid devtools socketName %q", socketName)
	}
	if strings.HasPrefix(s, "ios_webkit") {
		return nil
	}
	if !strings.Contains(s, "devtools_remote") {
		return fmt.Errorf("webview: socketName %q is not a recognized *_devtools_remote socket", socketName)
	}
	return nil
}

// ValidateSocketNameForPlatform validates socketName strictly for the target device platform
// (rejecting `ios_webkit*` socket names on Android devices and non-`ios_webkit*` socket names on iOS devices).
func ValidateSocketNameForPlatform(platform string, socketName string) error {
	return protocol.ValidateWebViewSocketNameForPlatform(platform, socketName)
}

// ValidateTargetID ensures targetID cannot inject path traversal into /devtools/page/<targetID>.
func ValidateTargetID(targetID string) error {
	t := strings.TrimSpace(targetID)
	if t == "" || t == "." || t == ".." || strings.Contains(t, "..") || !safeTargetIDPattern.MatchString(t) {
		return fmt.Errorf("webview: invalid CDP targetId %q", targetID)
	}
	return protocol.ValidateWebViewTargetID(t)
}

// ParseProcNetUnixSockets extracts unique DevTools abstract Unix domain socket names
// (such as `chrome_devtools_remote` and `webview_devtools_remote_<pid>`) from `/proc/net/unix`.
func ParseProcNetUnixSockets(procNetUnix string) []string {
	seen := make(map[string]bool)
	var sockets []string

	for _, rawLine := range strings.Split(procNetUnix, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		atIdx := strings.IndexByte(line, '@')
		if atIdx < 0 {
			continue
		}
		sock := strings.TrimSpace(line[atIdx+1:])
		// Strip trailing NULs or extra whitespace fields if present
		sock = strings.TrimRight(sock, "\x00")
		if sp := strings.IndexAny(sock, " \t\r\n\x00"); sp > 0 {
			sock = sock[:sp]
		}
		if !strings.Contains(sock, "devtools_remote") {
			continue
		}
		if ValidateSocketName(sock) != nil {
			continue
		}
		if !seen[sock] {
			seen[sock] = true
			sockets = append(sockets, sock)
		}
	}

	sort.Strings(sockets)
	return sockets
}

type rawCDPTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	Description          string `json:"description"`
	DevToolsFrontendURL  string `json:"devtoolsFrontendUrl"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

type rawCDPVersion struct {
	Browser        string `json:"Browser"`
	AndroidPackage string `json:"Android-Package"`
}

// ListAndroidWebViews discovers active `@chrome_devtools_remote*` and `@webview_devtools_remote_<pid>`
// abstract sockets on `serial`, resolves owning Android package names, and inspects `GET http://localhost/json`.
func ListAndroidWebViews(ctx context.Context, adbClient ADBTransport, serial string) ([]protocol.WebViewTarget, error) {
	if adbClient == nil {
		return nil, errors.New("webview: adbClient must not be nil")
	}
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return nil, errors.New("webview: device serial must not be empty")
	}

	unixOut, err := adbClient.ShellCommand(ctx, serial, "cat /proc/net/unix")
	if err != nil {
		return nil, fmt.Errorf("webview: read /proc/net/unix on %s: %w", serial, err)
	}

	sockets := ParseProcNetUnixSockets(unixOut)
	if len(sockets) == 0 {
		return []protocol.WebViewTarget{}, nil
	}

	pidPackages := resolveSocketPIDPackages(ctx, adbClient, serial, sockets)

	type socketResult struct {
		targets []protocol.WebViewTarget
	}
	results := make([]socketResult, len(sockets))
	var wg sync.WaitGroup

	for i, sock := range sockets {
		wg.Add(1)
		go func(idx int, socketName string) {
			defer wg.Done()
			pkg := pidPackages[extractTrailingPID(socketName)]
			targets, sErr := queryAndroidSocketTargets(ctx, adbClient, serial, socketName, pkg)
			if sErr == nil && len(targets) > 0 {
				results[idx] = socketResult{targets: targets}
			}
		}(i, sock)
	}
	wg.Wait()

	out := make([]protocol.WebViewTarget, 0)
	for _, r := range results {
		out = append(out, r.targets...)
	}
	return out, nil
}

func extractTrailingPID(socketName string) int {
	m := trailingPIDPattern.FindStringSubmatch(socketName)
	if len(m) != 2 {
		return 0
	}
	pid, _ := strconv.Atoi(m[1])
	return pid
}

func resolveSocketPIDPackages(ctx context.Context, adbClient ADBTransport, serial string, sockets []string) map[int]string {
	out := make(map[int]string)
	seenPID := make(map[int]bool)
	var pids []int
	for _, sock := range sockets {
		if pid := extractTrailingPID(sock); pid > 0 && !seenPID[pid] {
			seenPID[pid] = true
			pids = append(pids, pid)
		}
	}
	if len(pids) == 0 {
		return out
	}

	// Batch-read /proc/<pid>/cmdline in one non-destructive shell command
	var parts []string
	for _, pid := range pids {
		parts = append(parts, fmt.Sprintf(`printf "%d\t"; tr '\000' ' ' < /proc/%d/cmdline 2>/dev/null; printf "\n"`, pid, pid))
	}
	cmdOut, err := adbClient.ShellCommand(ctx, serial, strings.Join(parts, "; "))
	if err == nil {
		for _, rawLine := range strings.Split(cmdOut, "\n") {
			line := strings.TrimSpace(rawLine)
			tab := strings.IndexByte(line, '\t')
			if tab <= 0 {
				continue
			}
			pid, pErr := strconv.Atoi(strings.TrimSpace(line[:tab]))
			if pErr != nil || pid <= 0 {
				continue
			}
			fields := strings.Fields(strings.TrimSpace(line[tab+1:]))
			if len(fields) > 0 {
				pkg := cleanProcessToPackage(fields[0])
				if pkg != "" {
					out[pid] = pkg
				}
			}
		}
	}

	// Fallback to `ps` if any PID had unreadable /proc/<pid>/cmdline under strict SELinux
	var missing bool
	for _, pid := range pids {
		if out[pid] == "" {
			missing = true
			break
		}
	}
	if missing {
		if psOut, psErr := adbClient.ShellCommand(ctx, serial, "ps -A 2>/dev/null || ps"); psErr == nil {
			parsePSOutputForPIDs(psOut, seenPID, out)
		}
	}
	return out
}

func parsePSOutputForPIDs(psOut string, wanted map[int]bool, dst map[int]string) {
	for _, rawLine := range strings.Split(psOut, "\n") {
		fields := strings.Fields(rawLine)
		if len(fields) < 3 {
			continue
		}
		// Standard Android toybox `ps` puts PID in column 1 (`USER PID PPID ... NAME`)
		pid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		if !wanted[pid] || dst[pid] != "" {
			continue
		}
		pkg := cleanProcessToPackage(fields[len(fields)-1])
		if pkg != "" {
			dst[pid] = pkg
		}
	}
}

func cleanProcessToPackage(procName string) string {
	p := strings.TrimSpace(strings.Trim(procName, "\x00"))
	if colon := strings.IndexByte(p, ':'); colon > 0 {
		p = p[:colon]
	}
	return p
}

func newLocalAbstractHTTPClient(adbClient ADBTransport, serial, socketName string, timeout time.Duration) *http.Client {
	trans := &http.Transport{
		DialContext: func(dCtx context.Context, _, _ string) (net.Conn, error) {
			return adbClient.DialDeviceService(dCtx, serial, "localabstract:"+socketName)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{
		Transport: trans,
		Timeout:   timeout,
	}
}

func queryAndroidSocketTargets(
	ctx context.Context,
	adbClient ADBTransport,
	serial string,
	socketName string,
	pkgHint string,
) ([]protocol.WebViewTarget, error) {
	qCtx, cancel := context.WithTimeout(ctx, defaultCDPHTTPTimeout)
	defer cancel()

	hc := newLocalAbstractHTTPClient(adbClient, serial, socketName, defaultCDPHTTPTimeout)

	pkg := strings.TrimSpace(pkgHint)
	if pkg == "" {
		if vReq, err := http.NewRequestWithContext(qCtx, http.MethodGet, "http://localhost/json/version", nil); err == nil {
			if vResp, vErr := hc.Do(vReq); vErr == nil {
				body, _ := io.ReadAll(io.LimitReader(vResp.Body, 256*1024))
				_ = vResp.Body.Close()
				var ver rawCDPVersion
				if json.Unmarshal(body, &ver) == nil && strings.TrimSpace(ver.AndroidPackage) != "" {
					pkg = strings.TrimSpace(ver.AndroidPackage)
				}
			}
		}
	}
	if pkg == "" && strings.HasPrefix(socketName, "chrome_devtools_remote") {
		pkg = "com.android.chrome"
	}

	req, err := http.NewRequestWithContext(qCtx, http.MethodGet, "http://localhost/json", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp /json HTTP %d", resp.StatusCode)
	}
	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}

	var rawTargets []rawCDPTarget
	if err := json.Unmarshal(rawBytes, &rawTargets); err != nil {
		return nil, err
	}

	targets := make([]protocol.WebViewTarget, 0, len(rawTargets))
	for _, rt := range rawTargets {
		id := strings.TrimSpace(rt.ID)
		if id == "" && rt.WebSocketDebuggerURL != "" {
			if slash := strings.LastIndexByte(rt.WebSocketDebuggerURL, '/'); slash >= 0 {
				id = strings.TrimSpace(rt.WebSocketDebuggerURL[slash+1:])
			}
		}
		if id == "" {
			continue
		}
		typ := strings.TrimSpace(rt.Type)
		if typ == "" {
			typ = "page"
		}
		targets = append(targets, protocol.WebViewTarget{
			ID:                   id,
			SocketName:           socketName,
			PackageName:          pkg,
			Type:                 typ,
			Title:                rt.Title,
			URL:                  rt.URL,
			DevToolsFrontendURL:  rt.DevToolsFrontendURL,
			WebSocketDebuggerURL: rt.WebSocketDebuggerURL,
			Inspectable:          rt.WebSocketDebuggerURL != "" || id != "",
		})
	}
	return targets, nil
}

// DialAndroidCDPTarget opens a live CDP WebSocket connection to `ws://localhost/devtools/page/<targetID>`
// directly over `adbClient.DialDeviceService("localabstract:"+socketName)` with zero host port forwards.
func DialAndroidCDPTarget(
	ctx context.Context,
	adbClient ADBTransport,
	serial string,
	socketName string,
	targetID string,
) (*websocket.Conn, error) {
	if adbClient == nil {
		return nil, errors.New("webview: adbClient must not be nil")
	}
	if err := ValidateSocketNameForPlatform(protocol.PlatformAndroid, socketName); err != nil {
		return nil, err
	}
	if err := ValidateTargetID(targetID); err != nil {
		return nil, err
	}

	trans := &http.Transport{
		DialContext: func(dCtx context.Context, _, _ string) (net.Conn, error) {
			return adbClient.DialDeviceService(dCtx, strings.TrimSpace(serial), "localabstract:"+strings.TrimSpace(socketName))
		},
	}
	hc := &http.Client{Transport: trans}
	wsURL := "ws://localhost/devtools/page/" + strings.TrimSpace(targetID)

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient: hc,
	})
	if err != nil {
		return nil, fmt.Errorf("webview: dial CDP %s on %s (%s): %w", wsURL, serial, socketName, err)
	}
	conn.SetReadLimit(maxCDPFrameBytes)
	return conn, nil
}

// EvaluateJavaScript opens a CDP WebSocket to `ws://localhost/devtools/page/<targetID>` over ADB localabstract,
// executes `Runtime.evaluate` (or `Page.reload` / `Page.navigate`), and returns the formatted evaluation result.
func EvaluateJavaScript(
	ctx context.Context,
	adbClient ADBTransport,
	serial string,
	socketName string,
	targetID string,
	expression string,
) (protocol.WebViewEvalResult, error) {
	eCtx, cancel := context.WithTimeout(ctx, defaultCDPEvalTimeout)
	defer cancel()

	conn, err := DialAndroidCDPTarget(eCtx, adbClient, serial, socketName, targetID)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	defer conn.CloseNow()

	return evaluateOverCDPConn(eCtx, conn, expression)
}

type cdpRPCResponse struct {
	ID    int `json:"id"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Result struct {
		FrameID string `json:"frameId,omitempty"`
		Result  struct {
			Type        string          `json:"type"`
			Subtype     string          `json:"subtype,omitempty"`
			ClassName   string          `json:"className,omitempty"`
			Description string          `json:"description,omitempty"`
			Value       json.RawMessage `json:"value,omitempty"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
				Value       any    `json:"value"`
			} `json:"exception,omitempty"`
		} `json:"exceptionDetails,omitempty"`
	} `json:"result"`
}

func evaluateOverCDPConn(ctx context.Context, conn *websocket.Conn, expression string) (protocol.WebViewEvalResult, error) {
	trimmed := strings.TrimSpace(expression)
	if trimmed == "" {
		return protocol.WebViewEvalResult{}, errors.New("webview: expression must not be empty")
	}

	const reqID = 1
	var rpcReq map[string]any

	switch {
	case trimmed == "__cdp__:Page.reload" || trimmed == "Page.reload":
		rpcReq = map[string]any{
			"id":     reqID,
			"method": "Page.reload",
			"params": map[string]any{},
		}
	case strings.HasPrefix(trimmed, "__cdp__:Page.navigate:"):
		navURL := strings.TrimSpace(strings.TrimPrefix(trimmed, "__cdp__:Page.navigate:"))
		rpcReq = map[string]any{
			"id":     reqID,
			"method": "Page.navigate",
			"params": map[string]any{"url": navURL},
		}
	default:
		rpcReq = map[string]any{
			"id":     reqID,
			"method": "Runtime.evaluate",
			"params": map[string]any{
				"expression":    expression,
				"returnByValue": true,
				"awaitPromise":  true,
				"userGesture":   true,
			},
		}
	}

	reqBytes, err := json.Marshal(rpcReq)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	if err := conn.Write(ctx, websocket.MessageText, reqBytes); err != nil {
		return protocol.WebViewEvalResult{}, fmt.Errorf("webview: write CDP request: %w", err)
	}

	for {
		_, msgBytes, err := conn.Read(ctx)
		if err != nil {
			return protocol.WebViewEvalResult{}, fmt.Errorf("webview: read CDP response: %w", err)
		}
		var resp cdpRPCResponse
		if err := json.Unmarshal(msgBytes, &resp); err != nil {
			continue
		}
		if resp.ID != reqID {
			// Skip unsolicited CDP event notifications (`method` without matching `id`)
			continue
		}

		if resp.Error != nil {
			return protocol.WebViewEvalResult{
				Result:  resp.Error.Message,
				Type:    "error",
				IsError: true,
			}, nil
		}

		if ex := resp.Result.ExceptionDetails; ex != nil {
			detail := strings.TrimSpace(ex.Text)
			if ex.Exception != nil && strings.TrimSpace(ex.Exception.Description) != "" {
				if detail != "" && !strings.Contains(ex.Exception.Description, detail) {
					detail = detail + ": " + strings.TrimSpace(ex.Exception.Description)
				} else {
					detail = strings.TrimSpace(ex.Exception.Description)
				}
			}
			if detail == "" {
				detail = "Uncaught JavaScript exception"
			}
			return protocol.WebViewEvalResult{
				Result:  detail,
				Type:    "exception",
				IsError: true,
			}, nil
		}

		if rpcReq["method"] != "Runtime.evaluate" {
			if resp.Result.FrameID != "" {
				return protocol.WebViewEvalResult{Result: resp.Result.FrameID, Type: "navigation", IsError: false}, nil
			}
			return protocol.WebViewEvalResult{Result: "ok", Type: "command", IsError: false}, nil
		}

		return formatCDPRemoteObject(resp.Result.Result.Type, resp.Result.Result.Subtype, resp.Result.Result.Description, resp.Result.Result.Value), nil
	}
}

func formatCDPRemoteObject(typ, subtype, desc string, rawVal json.RawMessage) protocol.WebViewEvalResult {
	if typ == "undefined" {
		return protocol.WebViewEvalResult{Result: "undefined", Type: "undefined"}
	}
	if subtype == "null" {
		return protocol.WebViewEvalResult{Result: "null", Type: "null"}
	}
	trimmed := bytes.TrimSpace(rawVal)
	if len(trimmed) > 0 {
		if typ == "string" && trimmed[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmed, &s); err == nil {
				return protocol.WebViewEvalResult{Result: s, Type: typ}
			}
		}
		var pretty bytes.Buffer
		if (trimmed[0] == '{' || trimmed[0] == '[') && json.Indent(&pretty, trimmed, "", "  ") == nil {
			return protocol.WebViewEvalResult{Result: pretty.String(), Type: typ}
		}
		return protocol.WebViewEvalResult{Result: string(trimmed), Type: typ}
	}
	if desc != "" {
		return protocol.WebViewEvalResult{Result: desc, Type: typ}
	}
	return protocol.WebViewEvalResult{Result: "", Type: typ}
}

// BridgeCDPStream tunnels live CDP WebSocket messages 1:1 bidirectionally over a RawStreamSession StreamPipe
// so browser DevTools clients and the built-in AeroTest WebView Console work offline in air-gapped networks.
func BridgeCDPStream(ctx context.Context, cdpConn *websocket.Conn, pipe protocol.StreamPipe) error {
	if cdpConn == nil {
		return errors.New("webview: cdpConn must not be nil")
	}
	if pipe == nil {
		return errors.New("webview: StreamPipe must not be nil")
	}
	cdpConn.SetReadLimit(maxCDPFrameBytes)

	bCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	// Device CDP WebSocket -> Agent RawStream StreamPipe -> Browser Viewer
	go func() {
		defer wg.Done()
		for {
			_, msg, err := cdpConn.Read(bCtx)
			if err != nil {
				errCh <- err
				return
			}
			if len(msg) == 0 {
				continue
			}
			if wErr := pipe.SendBinaryFrame(bCtx, bytes.Clone(msg)); wErr != nil {
				errCh <- wErr
				return
			}
		}
	}()

	// Browser Viewer -> Agent RawStream StreamPipe -> Device CDP WebSocket
	go func() {
		defer wg.Done()
		for {
			msg, err := pipe.RecvBinaryFrame(bCtx)
			if err != nil {
				errCh <- err
				return
			}
			if len(msg) == 0 {
				continue
			}
			if wErr := cdpConn.Write(bCtx, websocket.MessageText, msg); wErr != nil {
				errCh <- wErr
				return
			}
		}
	}()

	firstErr := <-errCh
	cancel()
	_ = cdpConn.CloseNow()
	_ = pipe.Close()
	wg.Wait()

	if errors.Is(firstErr, context.Canceled) || errors.Is(firstErr, io.EOF) {
		return nil
	}
	return firstErr
}
