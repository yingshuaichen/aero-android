package server

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/yingshuaichen/aero-android/pkg/android"
	"github.com/yingshuaichen/aero-android/pkg/mcp"
	"github.com/yingshuaichen/aero-android/pkg/protocol"
	"github.com/yingshuaichen/aero-android/pkg/streampool"
)

//go:embed web/*
var embeddedWebFS embed.FS

// Config configures the aero-android local HTTP + WebSocket 60fps multi-tab remote & MCP server.
type Config struct {
	Version   string
	Manager   *android.Manager
	Pool      *streampool.Pool
	MCPServer *mcp.Server
}

// Server serves the embedded 60fps WebCodecs + 48kHz Audio Android Remote Studio,
// multi-tab WebSocket stream pool, REST APIs, WebView CDP endpoints, and Streamable HTTP MCP.
type Server struct {
	version string
	mgr     *android.Manager
	pool    *streampool.Pool
	mcpSrv  *mcp.Server
	mux     *http.ServeMux
}

func New(cfg Config) (*Server, error) {
	mgr := cfg.Manager
	if mgr == nil {
		mgr = android.NewManager(android.ManagerConfig{EnableU2: true})
	}
	pool := cfg.Pool
	if pool == nil {
		var err error
		pool, err = streampool.NewPool(streampool.PoolConfig{
			DefaultQuality:  protocol.ResolveQualityPreset(protocol.QualityOriginal),
			IdleGracePeriod: streampool.DefaultIdleGracePeriod,
			Starter: func(ctx context.Context, serial string, quality protocol.QualityConfig, pipe protocol.StreamPipe) (streampool.UpstreamHandle, error) {
				return mgr.StartStream(ctx, serial, quality, pipe, nil)
			},
		})
		if err != nil {
			return nil, err
		}
	}
	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = "0.3.2"
	}
	mcpSrv := cfg.MCPServer
	if mcpSrv == nil {
		mcpSrv = mcp.NewServer(ver, mgr)
	}

	s := &Server{
		version: ver,
		mgr:     mgr,
		pool:    pool,
		mcpSrv:  mcpSrv,
		mux:     http.NewServeMux(),
	}
	s.registerRoutes()
	return s, nil
}

func (s *Server) Pool() *streampool.Pool { return s.pool }

func (s *Server) Close() error {
	var firstErr error
	if s.pool != nil {
		if err := s.pool.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.mgr != nil {
		if err := s.mgr.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") && !isAllowedLocalRequest(r) {
		writeErr(w, http.StatusForbidden, "cross-origin request blocked")
		return
	}
	s.mux.ServeHTTP(w, r)
}

func isAllowedOrigin(origin, reqHost string) bool {
	if strings.TrimSpace(origin) == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, reqHost) {
		return true
	}
	h := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func isAllowedLocalRequest(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		if !isAllowedOrigin(origin, r.Host) {
			return false
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
			if !strings.HasPrefix(ct, "application/json") {
				return false
			}
		}
	}
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs == "cross-site" {
		return false
	}
	return true
}

func allowedWSOriginPatterns(reqHost string) []string {
	patterns := []string{"localhost:*", "127.0.0.1:*", "[::1]:*", "localhost", "127.0.0.1", "[::1]"}
	if h := strings.TrimSpace(reqHost); h != "" {
		patterns = append(patterns, h)
		if hostOnly, _, err := net.SplitHostPort(h); err == nil && hostOnly != "" {
			patterns = append(patterns, hostOnly+":*", hostOnly)
		}
	}
	return patterns
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/doctor", s.handleDoctor)
	s.mux.HandleFunc("GET /api/v1/devices", s.handleListDevices)
	s.mux.HandleFunc("GET /api/v1/streams", s.handleListStreams)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/status", s.handleDeviceStatus)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/screenshot", s.handleScreenshot)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/ui-tree", s.handleDumpUI)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/action", s.handleAction)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/apps", s.handleListApps)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/apps/launch", s.handleLaunchApp)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/apps/stop", s.handleStopApp)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/wireless", s.handleWireless)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/toasts", s.handleToasts)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/webviews", s.handleListWebViews)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/webviews/eval", s.handleEvalWebView)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/stream", s.handleDeviceStreamWS)
	s.mux.Handle("POST /api/v1/mcp", s.mcpSrv)

	sub, err := fs.Sub(embeddedWebFS, "web")
	if err == nil {
		s.mux.Handle("/", http.FileServer(http.FS(sub)))
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"name":          "aero-android",
		"version":       s.version,
		"activeStreams": len(s.pool.ActiveStats()),
	})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": s.version,
		"checks":  s.mgr.Doctor(r.Context()),
	})
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	list, err := s.mgr.DiscoverDevices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": list, "count": len(list)})
}

func (s *Server) handleListStreams(w http.ResponseWriter, _ *http.Request) {
	stats := s.pool.ActiveStats()
	writeJSON(w, http.StatusOK, map[string]any{"streams": stats, "count": len(stats)})
}

func (s *Server) handleDeviceStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.mgr.InspectStatus(r.Context(), r.PathValue("serial"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	raw, mime, err := s.mgr.Screenshot(r.Context(), r.PathValue("serial"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if mime == "" {
		mime = "image/png"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleDumpUI(w http.ResponseWriter, r *http.Request) {
	tree, err := s.mgr.DumpUI(r.Context(), r.PathValue("serial"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tree)
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	var pl protocol.AutomationActionPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&pl); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	pl.Serial = r.PathValue("serial")
	res, err := s.mgr.ExecuteAction(r.Context(), pl)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListApps(w http.ResponseWriter, r *http.Request) {
	includeSys := strings.EqualFold(r.URL.Query().Get("includeSystem"), "true") || r.URL.Query().Get("includeSystem") == "1"
	apps, err := s.mgr.ListApps(r.Context(), r.PathValue("serial"), includeSys)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": apps, "count": len(apps)})
}

func (s *Server) handleLaunchApp(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PackageName string `json:"packageName"`
		BundleID    string `json:"bundleId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	pkg := strings.TrimSpace(body.PackageName)
	if pkg == "" {
		pkg = strings.TrimSpace(body.BundleID)
	}
	if pkg == "" {
		writeErr(w, http.StatusBadRequest, "packageName is required")
		return
	}
	if err := s.mgr.LaunchApp(r.Context(), r.PathValue("serial"), pkg); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStopApp(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PackageName string `json:"packageName"`
		BundleID    string `json:"bundleId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	pkg := strings.TrimSpace(body.PackageName)
	if pkg == "" {
		pkg = strings.TrimSpace(body.BundleID)
	}
	if pkg == "" {
		writeErr(w, http.StatusBadRequest, "packageName is required")
		return
	}
	if err := s.mgr.StopApp(r.Context(), r.PathValue("serial"), pkg); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleWireless(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Port int `json:"port"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body)
	ep, err := s.mgr.EnableWirelessADB(r.Context(), r.PathValue("serial"), body.Port)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "endpoint": ep})
}

func (s *Server) handleToasts(w http.ResponseWriter, r *http.Request) {
	list, err := s.mgr.GetToasts(r.Context(), r.PathValue("serial"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"toasts": list, "count": len(list)})
}

func (s *Server) handleListWebViews(w http.ResponseWriter, r *http.Request) {
	list, err := s.mgr.ListWebViews(r.Context(), r.PathValue("serial"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"webviews": list, "count": len(list)})
}

func (s *Server) handleEvalWebView(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SocketName string `json:"socketName"`
		TargetID   string `json:"targetId"`
		Expression string `json:"expression"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Expression) == "" {
		writeErr(w, http.StatusBadRequest, "expression is required")
		return
	}
	res, err := s.mgr.EvalWebView(r.Context(), r.PathValue("serial"), body.SocketName, body.TargetID, body.Expression)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeviceStreamWS(w http.ResponseWriter, r *http.Request) {
	serial := strings.TrimSpace(r.PathValue("serial"))
	if serial == "" {
		writeErr(w, http.StatusBadRequest, "serial is required")
		return
	}
	readOnly := strings.EqualFold(r.URL.Query().Get("readonly"), "true") || r.URL.Query().Get("readonly") == "1"

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: allowedWSOriginPatterns(r.Host),
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(16 << 20)

	pipe := &wsStreamPipe{
		id:   fmt.Sprintf("ws-%d", time.Now().UnixNano()),
		conn: conn,
	}
	defer pipe.Close()
	_ = s.pool.AttachViewer(r.Context(), serial, pipe, readOnly)
}

type wsStreamPipe struct {
	id      string
	conn    *websocket.Conn
	writeMu sync.Mutex
	once    sync.Once
}

func (p *wsStreamPipe) SessionID() string { return p.id }

func (p *wsStreamPipe) SendBinaryFrame(ctx context.Context, frame []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return p.conn.Write(wCtx, websocket.MessageBinary, frame)
}

func (p *wsStreamPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	for {
		msgType, data, err := p.conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		if msgType == websocket.MessageBinary && len(data) > 0 {
			return data, nil
		}
	}
}

func (p *wsStreamPipe) Close() error {
	p.once.Do(func() {
		_ = p.conn.CloseNow()
	})
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}
