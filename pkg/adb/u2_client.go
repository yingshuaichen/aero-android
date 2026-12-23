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
	aeroU2BootWaitTimeout = 1500 * time.Millisecond
	aeroU2CircuitBackoff  = 30 * time.Second
)

type u2BreakerState struct {
	mu          sync.Mutex
	disabledTil map[string]time.Time
}

var globalU2Breaker = &u2BreakerState{
	disabledTil: make(map[string]time.Time),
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

func init() {
	defaultGetU2Toasts = func(ctx context.Context, c *Client, serial string) ([]protocol.AndroidToastEvent, error) {
		return c.fetchU2Toasts(ctx, serial)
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

// PingU2 checks whether the zero-install resident `aero-u2` agent is alive on `localabstract:aero_u2`.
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
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&payload); err != nil {
		return false
	}
	return payload.OK
}

// EnsureU2Running guarantees the zero-install `aero-u2.dex` resident daemon is pushed to `/data/local/tmp`
// and serving `localabstract:aero_u2` without installing any APK.
func (c *Client) EnsureU2Running(ctx context.Context, serial string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb u2: serial must not be empty")
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("AERO_ANDROID_DISABLE_U2")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("AERO_ANDROID_DISABLE_U2")), "true") {
		return errors.New("adb u2: disabled via AERO_ANDROID_DISABLE_U2")
	}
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
	if err := c.PushFile(ctx, serial, localDex, AeroU2RemoteDexPath, 0o644); err != nil {
		return fmt.Errorf("adb u2 push dex: %w", err)
	}

	launchCmd := fmt.Sprintf("CLASSPATH=%s app_process /data/local/tmp dev.aero.u2.AeroU2Main --socket %s >/dev/null 2>&1 &", AeroU2RemoteDexPath, AeroU2SocketName)
	_, _ = c.ShellCommandWithTimeout(ctx, serial, launchCmd, 1500*time.Millisecond)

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
func (c *Client) DumpUIHierarchyViaU2(ctx context.Context, serial string, fallbackWidth, fallbackHeight int, waitIdleMs int) (protocol.UIHierarchyResult, error) {
	if globalU2Breaker.isOpen(serial) {
		return protocol.UIHierarchyResult{}, errors.New("adb u2: circuit breaker open")
	}
	if !c.PingU2(ctx, serial) {
		if err := c.EnsureU2Running(ctx, serial); err != nil {
			globalU2Breaker.trip(serial, aeroU2CircuitBackoff)
			return protocol.UIHierarchyResult{}, err
		}
	}

	dCtx, cancel := context.WithTimeout(ctx, aeroU2DumpTimeout)
	defer cancel()
	hc := c.newU2HTTPClient(serial, aeroU2DumpTimeout)
	url := fmt.Sprintf("http://localhost/dump?waitIdle=%d", max(0, waitIdleMs))
	req, err := http.NewRequestWithContext(dCtx, http.MethodGet, url, nil)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		globalU2Breaker.trip(serial, aeroU2CircuitBackoff)
		return protocol.UIHierarchyResult{}, fmt.Errorf("adb u2 dump request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		globalU2Breaker.trip(serial, aeroU2CircuitBackoff)
		return protocol.UIHierarchyResult{}, fmt.Errorf("adb u2 dump HTTP %d", resp.StatusCode)
	}
	rawXML, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	res, err := ParseUIAutomatorXML(serial, string(rawXML), fallbackWidth, fallbackHeight)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	res.DumpSource = protocol.UIDumpSourceAeroU2
	EnrichCompactSnapshot(&res)
	globalU2Breaker.reset(serial)
	return res, nil
}

func (c *Client) fetchU2Toasts(ctx context.Context, serial string) ([]protocol.AndroidToastEvent, error) {
	if !c.PingU2(ctx, serial) {
		if err := c.EnsureU2Running(ctx, serial); err != nil {
			return []protocol.AndroidToastEvent{}, nil
		}
	}
	tCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	hc := c.newU2HTTPClient(serial, 2*time.Second)
	req, err := http.NewRequestWithContext(tCtx, http.MethodGet, "http://localhost/toasts", nil)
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
