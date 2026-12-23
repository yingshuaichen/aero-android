package adb

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

// PullFile pulls a file from an Android device over the binary-safe pure-Go ADB `sync:` RECV protocol,
// avoiding PTY CRLF corruption and failing cleanly when the remote path does not exist or exceeds maxBytes.
func (c *Client) PullFile(ctx context.Context, serial, remotePath string, maxBytes int64) ([]byte, error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return nil, errors.New("adb pull file: device serial must not be empty")
	}
	cleanPath := strings.TrimSpace(remotePath)
	if cleanPath == "" || !strings.HasPrefix(cleanPath, "/") || strings.ContainsAny(cleanPath, "\x00\r\n") {
		return nil, fmt.Errorf("adb pull file: invalid remote path %q", remotePath)
	}
	for _, seg := range strings.Split(cleanPath, "/") {
		if seg == ".." {
			return nil, fmt.Errorf("adb pull file: path traversal rejected %q", remotePath)
		}
	}
	if maxBytes <= 0 {
		maxBytes = 20 << 20 // 20 MiB default
	}

	conn, err := c.DialDeviceService(ctx, serial, "sync:")
	if err != nil {
		return nil, fmt.Errorf("adb pull file sync on %s: %w", serial, err)
	}
	defer conn.Close()

	doneWatch := make(chan struct{})
	defer close(doneWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-doneWatch:
		}
	}()

	// Send `RECV` + uint32 LE path length + path bytes.
	pathBytes := []byte(cleanPath)
	var reqHdr [8]byte
	copy(reqHdr[0:4], "RECV")
	binary.LittleEndian.PutUint32(reqHdr[4:8], uint32(len(pathBytes)))
	if err := writeAll(conn, reqHdr[:]); err != nil {
		return nil, wrapCtxErr(ctx, err)
	}
	if err := writeAll(conn, pathBytes); err != nil {
		return nil, wrapCtxErr(ctx, err)
	}

	var out []byte
	var chunkHdr [8]byte
	for {
		if _, err := io.ReadFull(conn, chunkHdr[:]); err != nil {
			return nil, wrapCtxErr(ctx, fmt.Errorf("adb pull file %q read header: %w", cleanPath, err))
		}
		tag := string(chunkHdr[0:4])
		size := binary.LittleEndian.Uint32(chunkHdr[4:8])
		switch tag {
		case "DATA":
			if int64(len(out))+int64(size) > maxBytes {
				return nil, fmt.Errorf("adb pull file %q exceeds %d byte limit", cleanPath, maxBytes)
			}
			chunk := make([]byte, size)
			if _, err := io.ReadFull(conn, chunk); err != nil {
				return nil, wrapCtxErr(ctx, fmt.Errorf("adb pull file %q read data: %w", cleanPath, err))
			}
			out = append(out, chunk...)
		case "DONE":
			return out, nil
		case "FAIL":
			msgLen := size
			if msgLen > maxFailMsgBytes {
				msgLen = maxFailMsgBytes
			}
			msgBuf := make([]byte, msgLen)
			_, _ = io.ReadFull(conn, msgBuf)
			return nil, fmt.Errorf("adb pull file %q failed: %s", cleanPath, strings.TrimSpace(string(msgBuf)))
		default:
			return nil, fmt.Errorf("adb pull file %q: unexpected sync tag %q", cleanPath, tag)
		}
	}
}
