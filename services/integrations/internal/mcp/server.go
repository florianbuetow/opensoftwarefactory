package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/transport"
)

// ServeNativeHTTP serves streamable-http MCP JSON-RPC requests backed by a NativeToolProvider.
func ServeNativeHTTP(
	w http.ResponseWriter,
	r *http.Request,
	provider domain.NativeToolProvider,
	inst *domain.Instance,
	auth domain.AuthProvider,
	maxBodyBytes int64,
) {
	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	if maxBodyBytes <= 0 {
		writeRPCError(w, nil, -32603, "max_mcp_body_bytes must be positive")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeRPCError(w, nil, -32700, "request body cannot be read")
		return
	}
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Method == "" {
		writeRPCError(w, req.ID, -32700, "invalid JSON-RPC request")
		return
	}

	switch req.Method {
	case "initialize":
		negotiated := protocolVersion
		if len(req.Params) > 0 {
			var initParams struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if unmarshalErr := json.Unmarshal(req.Params, &initParams); unmarshalErr == nil && strings.TrimSpace(initParams.ProtocolVersion) != "" {
				negotiated = strings.TrimSpace(initParams.ProtocolVersion)
			}
		}
		w.Header().Set("Mcp-Session-Id", inst.ID)
		writeRPCResult(w, req.ID, map[string]any{
			"protocolVersion": negotiated,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]string{
				"name":    "opensoftwarefactory-" + inst.Kind,
				"version": "1.0.0",
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})
	case toolsListMethod:
		writeRPCResult(w, req.ID, map[string]any{"tools": provider.Tools()})
	case toolsCallMethod:
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			writeRPCError(w, req.ID, -32602, "tools/call requires name")
			return
		}
		text, callErr := provider.CallTool(r.Context(), inst.Config, auth, params.Name, params.Arguments)
		if callErr != nil {
			var secrets []string
			if mat, matErr := auth.Material(r.Context()); matErr == nil {
				secrets = mat.Secrets()
			}
			writeRPCResult(w, req.ID, map[string]any{
				"content": []map[string]string{{"type": "text", "text": transport.Scrub(callErr.Error(), secrets...)}},
				"isError": true,
			})
			return
		}
		writeRPCResult(w, req.ID, map[string]any{
			"content": []map[string]string{{"type": "text", "text": text}},
			"isError": false,
		})
	default:
		writeRPCError(w, req.ID, -32601, "method not found: "+req.Method)
	}
}

func writeRPCResult(w http.ResponseWriter, id, result any) {
	w.Header().Set("Content-Type", "application/json")
	if data, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  mustMarshalJSON(result),
	}); err == nil {
		if _, writeErr := w.Write(data); writeErr != nil {
			return
		}
	}
}

func writeRPCError(w http.ResponseWriter, id any, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	if data, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: msg},
	}); err == nil {
		if _, writeErr := w.Write(data); writeErr != nil {
			return
		}
	}
}

func mustMarshalJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return data
}
