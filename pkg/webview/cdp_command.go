package webview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/coder/websocket"
	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

const maxCDPCommandResultBytes = 2 << 20 // 2 MiB bounded CDP response payload

// ExecuteAndroidCDPCommand dials a live Android WebView CDP WebSocket over pure-Go ADB localabstract
// and executes a single structured CDP JSON-RPC command (with optional pre-enabled domains).
func ExecuteAndroidCDPCommand(
	ctx context.Context,
	adbClient ADBTransport,
	serial string,
	socketName string,
	targetID string,
	method string,
	params json.RawMessage,
	preEnableDomains []string,
) (protocol.WebViewCDPCommandResult, error) {
	if err := validateCDPCommandArgs(method, params, preEnableDomains); err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	cCtx, cancel := context.WithTimeout(ctx, defaultCDPEvalTimeout)
	defer cancel()

	conn, err := DialAndroidCDPTarget(cCtx, adbClient, serial, socketName, targetID)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	defer conn.CloseNow()

	return executeCDPCommandOverConn(cCtx, conn, strings.TrimSpace(method), params, preEnableDomains)
}

func validateCDPCommandArgs(method string, params json.RawMessage, preEnableDomains []string) error {
	if err := protocol.ValidateCDPMethod(method); err != nil {
		return fmt.Errorf("webview: %w", err)
	}
	if len(preEnableDomains) > protocol.MaxCDPPreEnableDomains {
		return fmt.Errorf("webview: too many preEnableDomains (%d > %d)", len(preEnableDomains), protocol.MaxCDPPreEnableDomains)
	}
	for _, d := range preEnableDomains {
		if err := protocol.ValidateCDPDomain(d); err != nil {
			return fmt.Errorf("webview: %w", err)
		}
	}
	trimmed := bytes.TrimSpace(params)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if !json.Valid(trimmed) || trimmed[0] != '{' {
			return errors.New("webview: CDP params must be a valid JSON object")
		}
	}
	return nil
}

type rawCDPCommandRPCResponse struct {
	ID    int `json:"id"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

func sendSingleCDPJSONRPC(
	ctx context.Context,
	conn *websocket.Conn,
	reqID int,
	method string,
	params json.RawMessage,
) (rawCDPCommandRPCResponse, error) {
	p := bytes.TrimSpace(params)
	if len(p) == 0 || bytes.Equal(p, []byte("null")) {
		p = json.RawMessage("{}")
	}
	frame := struct {
		ID     int             `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}{
		ID:     reqID,
		Method: method,
		Params: p,
	}
	rawReq, err := json.Marshal(frame)
	if err != nil {
		return rawCDPCommandRPCResponse{}, err
	}
	if err := conn.Write(ctx, websocket.MessageText, rawReq); err != nil {
		return rawCDPCommandRPCResponse{}, fmt.Errorf("webview: write CDP command %s: %w", method, err)
	}
	for {
		_, msgBytes, err := conn.Read(ctx)
		if err != nil {
			return rawCDPCommandRPCResponse{}, fmt.Errorf("webview: read CDP response for %s: %w", method, err)
		}
		var resp rawCDPCommandRPCResponse
		if err := json.Unmarshal(msgBytes, &resp); err != nil {
			continue
		}
		if resp.ID != reqID {
			continue
		}
		return resp, nil
	}
}

func executeCDPCommandOverConn(
	ctx context.Context,
	conn *websocket.Conn,
	method string,
	params json.RawMessage,
	preEnableDomains []string,
) (protocol.WebViewCDPCommandResult, error) {
	nextID := 1
	seenDomain := make(map[string]bool, len(preEnableDomains))
	for _, rawDom := range preEnableDomains {
		dom := strings.TrimSpace(rawDom)
		if dom == "" || seenDomain[dom] {
			continue
		}
		seenDomain[dom] = true
		_, err := sendSingleCDPJSONRPC(ctx, conn, nextID, dom+".enable", json.RawMessage("{}"))
		nextID++
		if err != nil {
			return protocol.WebViewCDPCommandResult{}, err
		}
	}

	resp, err := sendSingleCDPJSONRPC(ctx, conn, nextID, method, params)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	if resp.Error != nil {
		return protocol.WebViewCDPCommandResult{
			Method:       method,
			IsError:      true,
			ErrorCode:    resp.Error.Code,
			ErrorMessage: resp.Error.Message,
		}, nil
	}
	if len(resp.Result) > maxCDPCommandResultBytes {
		return protocol.WebViewCDPCommandResult{
			Method:       method,
			IsError:      true,
			ErrorMessage: fmt.Sprintf("CDP result exceeded maximum size (%d bytes > %d bytes)", len(resp.Result), maxCDPCommandResultBytes),
		}, nil
	}
	resCopy := bytes.TrimSpace(resp.Result)
	if len(resCopy) == 0 {
		resCopy = json.RawMessage("{}")
	}
	return protocol.WebViewCDPCommandResult{
		Method:  method,
		Result:  append(json.RawMessage(nil), resCopy...),
		IsError: false,
	}, nil
}
