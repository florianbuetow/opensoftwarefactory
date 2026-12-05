// Package mcp provides streamable-http proxying and native JSON-RPC MCP serving.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/transport"
)

var requestHeaders = []string{
	"Accept",
	"Content-Type",
	"Mcp-Session-Id",
	"MCP-Protocol-Version",
	"Last-Event-ID",
}

var responseHeaders = []string{
	"Content-Type",
	"Mcp-Session-Id",
	"MCP-Protocol-Version",
	"Cache-Control",
}

const protocolVersion = "2025-11-25"

type rpcRequest struct {
	ID      any    `json:"id,omitempty"`
	Params  any    `json:"params,omitempty"`
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
}

type rpcError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}

type rpcResponse struct {
	ID      any             `json:"id,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
	JSONRPC string          `json:"jsonrpc"`
	Result  json.RawMessage `json:"result,omitempty"`
}

// ProxyHTTP forwards a streamable-http MCP request to upstream with injected headers.
func ProxyHTTP(w http.ResponseWriter, r *http.Request, client *http.Client, upstream domain.MCPUpstream, maxBodyBytes int64) {
	if _, err := transport.ValidateHTTPURL(upstream.URL); err != nil {
		writeProxyError(w, http.StatusBadGateway, err.Error())
		return
	}
	var body []byte
	var err error
	if r.Method != http.MethodDelete {
		if maxBodyBytes <= 0 {
			writeProxyError(w, http.StatusInternalServerError, "max_mcp_body_bytes must be positive")
			return
		}
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			writeProxyError(w, http.StatusBadRequest, fmt.Sprintf("reading MCP request body: %v", err))
			return
		}
	}
	var reader io.Reader = http.NoBody
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstream.URL, reader)
	if err != nil {
		writeProxyError(w, http.StatusBadGateway, err.Error())
		return
	}
	for _, key := range requestHeaders {
		if val := r.Header.Get(key); val != "" {
			upReq.Header.Set(key, val)
		}
	}
	upReq.Header.Del("Cookie")
	upReq.Header.Del("Authorization")
	for k, v := range upstream.Headers {
		upReq.Header.Set(k, v)
	}

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if client != nil {
		cp := *client
		cp.CheckRedirect = noRedirect.CheckRedirect
		noRedirect = &cp
	}
	resp, err := noRedirect.Do(upReq)
	if err != nil {
		writeProxyError(w, http.StatusBadGateway, "reaching upstream MCP server: "+transport.Scrub(err.Error(), upstream.Secrets...))
		return
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			return
		}
	}()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		writeProxyError(w, http.StatusBadGateway, "upstream MCP server redirected unexpectedly")
		return
	}
	for _, key := range responseHeaders {
		if val := resp.Header.Get(key); val != "" {
			w.Header().Set(key, val)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, copyErr := io.Copy(w, resp.Body); copyErr != nil {
		return
	}
}

// ProbeUpstream executes an MCP initialize + tools/list check against an upstream server.
func ProbeUpstream(ctx context.Context, tc *transport.Client, upstream domain.MCPUpstream) ([]domain.ToolSpec, error) {
	sessionID, err := initializeUpstream(ctx, tc, upstream)
	if err != nil {
		return nil, err
	}
	if notifyErr := notifyInitialized(ctx, tc, upstream, sessionID); notifyErr != nil {
		return nil, notifyErr
	}
	raw, _, err := sendRPC(ctx, tc, upstream, sessionID, rpcRequest{
		JSONRPC: "2.0",
		ID:      2,
		Method:  "tools/list",
		Params:  map[string]any{},
	})
	if err != nil {
		return nil, err
	}
	var res struct {
		Tools []domain.ToolSpec `json:"tools"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decoding upstream tools/list result: %w", err)
	}
	return res.Tools, nil
}

// CallUpstreamTool invokes one named MCP tool against an upstream streamable-http server.
func CallUpstreamTool(ctx context.Context, tc *transport.Client, upstream domain.MCPUpstream, tool string, args json.RawMessage) (string, error) {
	sessionID, err := initializeUpstream(ctx, tc, upstream)
	if err != nil {
		return "", err
	}
	if notifyErr := notifyInitialized(ctx, tc, upstream, sessionID); notifyErr != nil {
		return "", notifyErr
	}
	var parsedArgs any = map[string]any{}
	if len(bytes.TrimSpace(args)) > 0 {
		if jsonErr := json.Unmarshal(args, &parsedArgs); jsonErr != nil {
			return "", fmt.Errorf("invalid tool arguments JSON: %w", jsonErr)
		}
	}
	raw, _, err := sendRPC(ctx, tc, upstream, sessionID, rpcRequest{
		JSONRPC: "2.0",
		ID:      3,
		Method:  "tools/call",
		Params: map[string]any{
			"name":      tool,
			"arguments": parsedArgs,
		},
	})
	if err != nil {
		return "", err
	}
	return formatToolResult(raw)
}

func initializeUpstream(ctx context.Context, tc *transport.Client, upstream domain.MCPUpstream) (string, error) {
	_, sessionID, err := sendRPC(ctx, tc, upstream, "", rpcRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params: map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo": map[string]string{
				"name":    "opensoftwarefactory-integrations",
				"version": "1.0.0",
			},
		},
	})
	return sessionID, err
}

func notifyInitialized(ctx context.Context, tc *transport.Client, upstream domain.MCPUpstream, sessionID string) error {
	payload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	})
	if err != nil {
		return err
	}
	headers := mcpHeaders(upstream, sessionID)
	_, err = tc.Do(ctx, http.MethodPost, upstream.URL, headers, payload, upstream.Secrets...)
	return err
}

func sendRPC(ctx context.Context, tc *transport.Client, upstream domain.MCPUpstream, sessionID string, rpc rpcRequest) (json.RawMessage, string, error) {
	payload, err := json.Marshal(rpc)
	if err != nil {
		return nil, "", err
	}
	headers := mcpHeaders(upstream, sessionID)
	res, err := tc.Do(ctx, http.MethodPost, upstream.URL, headers, payload, upstream.Secrets...)
	if err != nil {
		return nil, "", err
	}
	if res.StatusCode/100 != 2 {
		return nil, "", fmt.Errorf("upstream MCP returned %d: %s", res.StatusCode, transport.Scrub(strings.TrimSpace(string(res.Body)), upstream.Secrets...))
	}
	nextSession := strings.TrimSpace(res.Headers.Get("Mcp-Session-Id"))
	if nextSession == "" {
		nextSession = sessionID
	}
	parsed, err := extractRPCResponse(res.Headers.Get("Content-Type"), res.Body)
	if err != nil {
		return nil, nextSession, fmt.Errorf("decoding upstream MCP response: %w", err)
	}
	if parsed.Error != nil {
		return nil, nextSession, fmt.Errorf("upstream MCP error (%d): %s", parsed.Error.Code, transport.Scrub(parsed.Error.Message, upstream.Secrets...))
	}
	return parsed.Result, nextSession, nil
}

func mcpHeaders(upstream domain.MCPUpstream, sessionID string) map[string]string {
	headers := map[string]string{
		"Content-Type":         "application/json",
		"Accept":               "application/json, text/event-stream",
		"MCP-Protocol-Version": protocolVersion,
	}
	if sessionID != "" {
		headers["Mcp-Session-Id"] = sessionID
	}
	for k, v := range upstream.Headers {
		headers[k] = v
	}
	return headers
}

func extractRPCResponse(contentType string, body []byte) (rpcResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return rpcResponse{}, errors.New("empty response body")
	}
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") || bytes.HasPrefix(trimmed, []byte("event:")) || bytes.HasPrefix(trimmed, []byte("data:")) {
		scanner := bufio.NewScanner(bytes.NewReader(trimmed))
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		var dataLines []string
		for scanner.Scan() {
			line := scanner.Text()
			if after, ok := strings.CutPrefix(line, "data:"); ok {
				dataLines = append(dataLines, strings.TrimSpace(after))
			} else if line == "" && len(dataLines) > 0 {
				var out rpcResponse
				if json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &out) == nil && (out.Result != nil || out.Error != nil) {
					return out, nil
				}
				dataLines = nil
			}
		}
		if len(dataLines) > 0 {
			var out rpcResponse
			if err := json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &out); err == nil {
				return out, nil
			}
		}
		return rpcResponse{}, errors.New("no JSON-RPC payload in event stream")
	}
	var out rpcResponse
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return rpcResponse{}, err
	}
	return out, nil
}

func formatToolResult(raw json.RawMessage) (string, error) {
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if unmarshalErr := json.Unmarshal(raw, &res); unmarshalErr != nil {
		return "", fmt.Errorf("decoding tool call result: %w", unmarshalErr)
	}
	var parts []string
	for _, item := range res.Content {
		if item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if text == "" {
		text = string(raw)
	}
	if res.IsError {
		return "", errors.New(text)
	}
	return text, nil
}

func writeProxyError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if data, err := json.Marshal(map[string]string{"error": msg}); err == nil {
		if _, writeErr := w.Write(data); writeErr != nil {
			return
		}
	}
}
