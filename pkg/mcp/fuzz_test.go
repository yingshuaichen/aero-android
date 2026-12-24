package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func FuzzMCPServerJSONRPC(f *testing.F) {
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":"req-2","method":"tools/list"}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tap","arguments":{"ref":"#E1","expectedSnapshotId":"snap_and1"}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_toasts","arguments":{}}}`))
	f.Add([]byte(`{malformed`))
	f.Add([]byte{})

	srv := NewServer("0.3.1", fakeAndroidBackend{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(data))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		var out bytes.Buffer
		_ = srv.ServeStdio(context.Background(), bytes.NewReader(data), &out, io.Discard)
	})
}

func TestChaos_MCPStdio_MalformedAndConcurrentCancel(t *testing.T) {
	srv := NewServer("0.3.1", fakeAndroidBackend{})

	input := strings.Join([]string{
		"garbage-line",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":123}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
	}, "\n")
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out, io.Discard); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	if !strings.Contains(out.String(), "-32700") || !strings.Contains(out.String(), `"id":2`) {
		t.Fatalf("unexpected stdio output: %s", out.String())
	}

	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStdio(ctx, pr, io.Discard, io.Discard)
	}()
	_, _ = pw.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"))
	cancel()
	_ = pw.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeStdio hung after cancel")
	}
}
