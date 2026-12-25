package adb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

const (
	AeroU2SocketName      = "aero_u2"
	AeroU2RemoteDexPath   = "/data/local/tmp/aero-u2.dex"
	aeroU2PingTimeout     = 450 * time.Millisecond
	aeroU2DumpTimeout     = 2200 * time.Millisecond
	aeroU2BootWaitTimeout = 1800 * time.Millisecond
	aeroU2CircuitBackoff  = 30 * time.Second
)

type u2BreakerState struct {
	mu          sync.Mutex
	disabledTil map[string]time.Time
}

var (
	globalU2Breaker = &u2BreakerState{
		disabledTil: make(map[string]time.Time),
	}
	u2StartLocksMu sync.Mutex
	u2StartLocks   = make(map[string]*sync.Mutex)
)

func u2LockForSerial(serial string) *sync.Mutex {
	u2StartLocksMu.Lock()
	defer u2StartLocksMu.Unlock()
	m, ok := u2StartLocks[serial]
	if !ok {
		m = &sync.Mutex{}
		u2StartLocks[serial] = m
	}
	return m
}

func (b *u2BreakerState) isOpen(serial string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	until, ok := b.disabledTil[serial]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(b.disabledTil, serial)
		return false
	}
	return true
}

func (b *u2BreakerState) trip(serial string, dur time.Duration) {
	b.mu.Lock()
	b.disabledTil[serial] = time.Now().Add(dur)
	b.mu.Unlock()
}

func (b *u2BreakerState) reset(serial string) {
	b.mu.Lock()
	delete(b.disabledTil, serial)
	b.mu.Unlock()
}

func isU2EnvDisabled() bool {
	for _, key := range []string{"AERO_ANDROID_DISABLE_U2", "AEROTEST_DISABLE_U2"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return strings.EqualFold(v, "1") || strings.EqualFold(v, "true")
		}
	}
	return false
}

func init() {
	defaultGetU2Toasts = func(ctx context.Context, c *Client, serial string) ([]protocol.AndroidToastEvent, error) {
		return c.GetU2ToastsWithClear(ctx, serial, false)
	}
}

func (c *Client) newU2HTTPClient(serial string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(dCtx context.Context, _, _ string) (net.Conn, error) {
				return c.DialDeviceService(dCtx, serial, "localabstract:"+AeroU2SocketName)
			},
			DisableKeepAlives: true,
		},
	}
}

// PingU2 checks whether the zero-install resident `aero-u2` agent is alive and connected on `localabstract:aero_u2`.
func (c *Client) PingU2(ctx context.Context, serial string) bool {
	pCtx, cancel := context.WithTimeout(ctx, aeroU2PingTimeout)
	defer cancel()
	hc := c.newU2HTTPClient(serial, aeroU2PingTimeout)
	req, err := http.NewRequestWithContext(pCtx, http.MethodGet, "http://localhost/ping", nil)
	if err != nil {
		return false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		OK        bool  `json:"ok"`
		Connected *bool `json:"connected"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&payload); err != nil {
		return false
	}
	if !payload.OK {
		return false
	}
	if payload.Connected != nil && !*payload.Connected {
		return false
	}
	return true
}

// StopU2 requests graceful shutdown of the resident `aero-u2` process on `serial`.
func (c *Client) StopU2(ctx context.Context, serial string) error {
	sCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	hc := c.newU2HTTPClient(serial, 1200*time.Millisecond)
	req, err := http.NewRequestWithContext(sCtx, http.MethodPost, "http://localhost/shutdown", nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

// EnsureU2Running guarantees the zero-install `aero-u2.dex` resident daemon is pushed read-only (0444)
// to `/data/local/tmp` (Android 14–16 Safer DCL compliant) and serving `localabstract:aero_u2`.
func (c *Client) EnsureU2Running(ctx context.Context, serial string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb u2: serial must not be empty")
	}
	if isU2EnvDisabled() {
		return errors.New("adb u2: disabled via AERO_ANDROID_DISABLE_U2")
	}
	if c.PingU2(ctx, serial) {
		return nil
	}

	mu := u2LockForSerial(serial)
	mu.Lock()
	defer mu.Unlock()

	// Re-check after acquiring per-serial startup lock.
	if c.PingU2(ctx, serial) {
		return nil
	}
	if c.deps == nil {
		return errors.New("adb u2: deps manager is nil")
	}
	localDex, err := c.deps.ResolveAeroU2Dex()
	if err != nil {
		return err
	}

	// Best-effort shut down any stale disconnected instance and unlink previous read-only dex before re-pushing.
	_ = c.StopU2(ctx, serial)
	_, _ = c.ShellCommandWithTimeout(ctx, serial, "rm -f "+AeroU2RemoteDexPath, 1500*time.Millisecond)

	// Mode 0444 (read-only) is mandatory on Android 14–16 (API 34+) Safer Dynamic Code Loading.
	if err := c.PushFile(ctx, serial, localDex, AeroU2RemoteDexPath, 0o444); err != nil {
		return fmt.Errorf("adb u2 push dex: %w", err)
	}

	// Detach stdin/stdout/stderr with nohup so legacy shell PTY close (SIGHUP) never kills the daemon.
	launchCmd := fmt.Sprintf(
		"chmod 0444 %s 2>/dev/null; nohup sh -c 'CLASSPATH=%s app_process /data/local/tmp dev.aero.u2.AeroU2Main --socket %s' </dev/null >/dev/null 2>&1 &",
		AeroU2RemoteDexPath, AeroU2RemoteDexPath, AeroU2SocketName,
	)
	if _, lErr := c.ShellCommandWithTimeout(ctx, serial, launchCmd, 1500*time.Millisecond); lErr != nil {
		return fmt.Errorf("adb u2 launch: %w", lErr)
	}

	deadline := time.Now().Add(aeroU2BootWaitTimeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.PingU2(ctx, serial) {
			globalU2Breaker.reset(serial)
			return nil
		}
		time.Sleep(80 * time.Millisecond)
	}
	return errors.New("adb u2: resident daemon did not become ready on localabstract:aero_u2")
}

// DumpUIHierarchyViaU2 fetches the multi-window UI hierarchy XML directly from `localabstract:aero_u2`
// with `waitIdle=0` (typically 80–200ms, never hanging on animations/videos).
// On cold start it automatically pushes & launches zero-install `aero-u2.dex` once, tripping a 30s
// circuit breaker if the device/ROM rejects UiAutomation so fallback engines take over seamlessly.
func (c *Client) DumpUIHierarchyViaU2(ctx context.Context, serial string, fallbackWidth, fallbackHeight int, waitIdleMs int) (protocol.UIHierarchyResult, error) {
	if isU2EnvDisabled() {
		return protocol.UIHierarchyResult{}, errors.New("adb u2: disabled via AERO_ANDROID_DISABLE_U2")
	}
	if globalU2Breaker.isOpen(serial) {
		return protocol.UIHierarchyResult{}, errors.New("adb u2: circuit breaker open")
	}

	rawXML, err := c.fetchU2DumpXML(ctx, serial, waitIdleMs)
	if err != nil {
		// Cold start or evicted UiAutomation: ensure resident daemon is running and retry once.
		if bootErr := c.EnsureU2Running(ctx, serial); bootErr != nil {
			globalU2Breaker.trip(serial, aeroU2CircuitBackoff)
			return protocol.UIHierarchyResult{}, bootErr
		}
		rawXML, err = c.fetchU2DumpXML(ctx, serial, waitIdleMs)
		if err != nil {
			globalU2Breaker.trip(serial, aeroU2CircuitBackoff)
			return protocol.UIHierarchyResult{}, err
		}
	}

	res, err := ParseUIAutomatorXML(serial, string(rawXML), fallbackWidth, fallbackHeight)
	if err != nil {
		globalU2Breaker.trip(serial, aeroU2CircuitBackoff)
		return protocol.UIHierarchyResult{}, err
	}
	res.DumpSource = protocol.UIDumpSourceAeroU2
	EnrichCompactSnapshot(&res)
	globalU2Breaker.reset(serial)
	return res, nil
}

func (c *Client) fetchU2DumpXML(ctx context.Context, serial string, waitIdleMs int) ([]byte, error) {
	dCtx, cancel := context.WithTimeout(ctx, aeroU2DumpTimeout)
	defer cancel()
	hc := c.newU2HTTPClient(serial, aeroU2DumpTimeout)
	reqURL := fmt.Sprintf("http://localhost/dump?waitIdle=%d", max(0, waitIdleMs))
	req, err := http.NewRequestWithContext(dCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("adb u2 dump request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("adb u2 dump HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// GetU2ToastsWithClear returns recent Android Toast events captured by resident `aero-u2`,
// optionally clearing the device-side Toast ring buffer when `clear` is true.
func (c *Client) GetU2ToastsWithClear(ctx context.Context, serial string, clear bool) ([]protocol.AndroidToastEvent, error) {
	if !c.PingU2(ctx, serial) {
		if err := c.EnsureU2Running(ctx, serial); err != nil {
			return []protocol.AndroidToastEvent{}, nil
		}
	}
	tCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	hc := c.newU2HTTPClient(serial, 2*time.Second)
	endpoint := "http://localhost/toasts"
	if clear {
		endpoint += "?clear=1"
	}
	req, err := http.NewRequestWithContext(tCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("adb u2 toasts HTTP %d", resp.StatusCode)
	}
	var out []protocol.AndroidToastEvent
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []protocol.AndroidToastEvent{}
	}
	return out, nil
}
