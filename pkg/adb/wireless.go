package adb

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

var wlanIPv4Re = regexp.MustCompile(`\b(?:inet(?:\s+addr:)?\s*)((?:25[0-5]|2[0-4]\d|1?\d?\d)(?:\.(?:25[0-5]|2[0-4]\d|1?\d?\d)){3})\b`)

// ParseAndroidWLANIP extracts the first non-loopback IPv4 address from `ip addr show wlan0` or `ifconfig wlan0`.
func ParseAndroidWLANIP(raw string) (string, bool) {
	matches := wlanIPv4Re.FindAllStringSubmatch(raw, -1)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		ip := strings.TrimSpace(m[1])
		if ip == "" || strings.HasPrefix(ip, "127.") || ip == "0.0.0.0" {
			continue
		}
		return ip, true
	}
	return "", false
}

// EnableTCPIP switches a USB-attached Android `adbd` to TCP/IP mode via `tcpip:<port>` over ADB Smart Socket.
func (c *Client) EnableTCPIP(ctx context.Context, serial string, port int) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return fmt.Errorf("adb tcpip: serial must not be empty")
	}
	if port < 1024 || port > 65535 {
		return fmt.Errorf("adb tcpip: invalid port %d", port)
	}
	conn, ioCtx, cancel, err := c.dialForCommand(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	defer conn.Close()

	if err := sendRequestExpectOkay(conn, "host:transport:"+serial); err != nil {
		return wrapCtxErr(ioCtx, err)
	}
	if err := sendRequestExpectOkay(conn, fmt.Sprintf("tcpip:%d", port)); err != nil {
		return wrapCtxErr(ioCtx, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(conn, 256))
	return nil
}

// ConnectTCP instructs the host ADB server to connect to a network endpoint (`host:connect:<ip>:<port>`).
func (c *Client) ConnectTCP(ctx context.Context, endpoint string) error {
	ep := strings.TrimSpace(endpoint)
	if ep == "" || strings.ContainsAny(ep, " \t\r\n") {
		return fmt.Errorf("adb connect: invalid endpoint %q", endpoint)
	}
	conn, ioCtx, cancel, err := c.dialForCommand(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	defer conn.Close()

	if err := sendRequestExpectOkay(conn, "host:connect:"+ep); err != nil {
		return wrapCtxErr(ioCtx, err)
	}
	msg, err := readLengthPrefixedString(conn)
	if err != nil {
		return wrapCtxErr(ioCtx, err)
	}
	low := strings.ToLower(msg)
	if strings.Contains(low, "unable to connect") || strings.Contains(low, "failed to connect") || strings.Contains(low, "cannot connect") {
		return fmt.Errorf("adb connect %s: %s", ep, strings.TrimSpace(msg))
	}
	return nil
}

// EnableWirelessADB detects the device's Wi-Fi IPv4 address on `wlan0`, switches `adbd` to TCP/IP mode
// (`tcpip:<port>`), and tells the host ADB server to connect (`host:connect:<ip>:<port>`).
func (c *Client) EnableWirelessADB(ctx context.Context, serial string, port int) (string, error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return "", fmt.Errorf("adb wireless: device serial must not be empty")
	}
	if port <= 0 {
		port = 5555
	}
	if port < 1024 || port > 65535 {
		return "", fmt.Errorf("adb wireless: invalid TCP port %d (expected 1024..65535)", port)
	}

	out, err := c.ShellCommand(ctx, serial, "ip -f inet addr show wlan0 2>/dev/null || ip -f inet addr show wlan1 2>/dev/null || ifconfig wlan0 2>/dev/null || ifconfig eth0 2>/dev/null")
	if err != nil {
		return "", fmt.Errorf("adb wireless: query Wi-Fi IP on %s: %w", serial, err)
	}
	ip, ok := ParseAndroidWLANIP(out)
	if !ok {
		return "", fmt.Errorf("adb wireless: unable to detect Wi-Fi IPv4 address on %s (ensure Wi-Fi is connected)", serial)
	}

	if err := c.EnableTCPIP(ctx, serial, port); err != nil {
		return "", fmt.Errorf("adb wireless: enable tcpip %d on %s: %w", port, serial, err)
	}
	endpoint := fmt.Sprintf("%s:%d", ip, port)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * 800 * time.Millisecond):
			}
		} else if c.Addr() == DefaultServerAddr {
			// Give adbd a short window to restart in TCP mode on physical USB devices.
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(1200 * time.Millisecond):
			}
		}
		if err := c.ConnectTCP(ctx, endpoint); err == nil {
			return endpoint, nil
		} else {
			lastErr = err
		}
	}
	return "", fmt.Errorf("adb wireless: connect %s: %w", endpoint, lastErr)
}
