package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yingshuaichen/aero-android/pkg/android"
)

func TestServer_HealthMCPAndEmbeddedWeb(t *testing.T) {
	mgr := android.NewManager(android.ManagerConfig{ADBAddr: "127.0.0.1:1"})
	srv, err := New(Config{Version: "0.1.0", Manager: mgr})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"aero-android"`) {
		t.Fatalf("unexpected health response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	mcpBody := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/mcp", mcpBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/v1/mcp, got %d", rec.Code)
	}
	var rpcResp struct {
		Result struct {
			Tools []any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil || len(rpcResp.Result.Tools) != 24 {
		t.Fatalf("expected 24 MCP tools, got %d (%s)", len(rpcResp.Result.Tools), rec.Body.String())
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "aero-android") {
		t.Fatalf("expected embedded web UI, got code=%d", rec.Code)
	}
}
