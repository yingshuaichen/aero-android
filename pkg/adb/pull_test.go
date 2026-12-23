package adb

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestClient_PullFile_BinarySafeSyncRecvAndFailOnMissing(t *testing.T) {
	wantPayload := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x0a, 0xff}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				// Read host:transport:<serial>
				var lenHex [4]byte
				if _, err := io.ReadFull(c, lenHex[:]); err != nil {
					return
				}
				var n int
				for _, b := range lenHex {
					n <<= 4
					if b >= '0' && b <= '9' {
						n |= int(b - '0')
					} else if b >= 'a' && b <= 'f' {
						n |= int(b-'a') + 10
					}
				}
				buf := make([]byte, n)
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}
				_, _ = c.Write([]byte("OKAY"))

				// Read sync:
				if _, err := io.ReadFull(c, lenHex[:]); err != nil {
					return
				}
				n = 0
				for _, b := range lenHex {
					n <<= 4
					if b >= '0' && b <= '9' {
						n |= int(b - '0')
					} else if b >= 'a' && b <= 'f' {
						n |= int(b-'a') + 10
					}
				}
				buf = make([]byte, n)
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}
				_, _ = c.Write([]byte("OKAY"))

				// Read RECV + uint32 path len + path
				var hdr [8]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil {
					return
				}
				pLen := binary.LittleEndian.Uint32(hdr[4:8])
				pBuf := make([]byte, pLen)
				if _, err := io.ReadFull(c, pBuf); err != nil {
					return
				}
				if string(pBuf) == "/data/local/tmp/sample.png" {
					var dHdr [8]byte
					copy(dHdr[0:4], "DATA")
					binary.LittleEndian.PutUint32(dHdr[4:8], uint32(len(wantPayload)))
					_, _ = c.Write(dHdr[:])
					_, _ = c.Write(wantPayload)
					var doneHdr [8]byte
					copy(doneHdr[0:4], "DONE")
					_, _ = c.Write(doneHdr[:])
				} else {
					msg := "No such file or directory"
					var fHdr [8]byte
					copy(fHdr[0:4], "FAIL")
					binary.LittleEndian.PutUint32(fHdr[4:8], uint32(len(msg)))
					_, _ = c.Write(fHdr[:])
					_, _ = c.Write([]byte(msg))
				}
			}(conn)
		}
	}()

	client := NewClientWithConfig(Config{Addr: ln.Addr().String(), CommandTimeout: 2 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	got, err := client.PullFile(ctx, "SER-1", "/data/local/tmp/sample.png", 1024)
	if err != nil {
		t.Fatalf("PullFile valid: %v", err)
	}
	if !bytes.Equal(got, wantPayload) {
		t.Fatalf("PullFile binary mismatch: got %x want %x", got, wantPayload)
	}

	if _, err := client.PullFile(ctx, "SER-1", "/data/local/tmp/missing.bin", 1024); err == nil || !strings.Contains(err.Error(), "No such file") {
		t.Fatalf("expected missing file error, got %v", err)
	}
	if _, err := client.PullFile(ctx, "SER-1", "/data/local/tmp/../etc/hosts", 1024); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
}
