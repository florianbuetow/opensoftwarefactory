package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/transport"
)

type staticAuth domain.AuthMaterial

func (s staticAuth) Material(context.Context) (domain.AuthMaterial, error) {
	return domain.AuthMaterial(s), nil
}

type fakeNative struct {
	ts *domain.ToolSet
}

func (f *fakeNative) Tools() []domain.ToolSpec { return f.ts.Tools() }
func (f *fakeNative) CallTool(ctx context.Context, cfg json.RawMessage, auth domain.AuthProvider, tool string, args json.RawMessage) (string, error) {
	return f.ts.Call(ctx, cfg, auth, tool, args)
}

func TestProxyAndNativeMCP(t *testing.T) {
	t.Parallel()
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-secret" || r.Header.Get("Cookie") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "unauthorized upstream-secret")
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Mcp-Session-Id", "sess-1")
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2025-03-26\"}}\n\n")
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"echo","description":"echoes","inputSchema":{"type":"object"}}]}}`)
		case "tools/call":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"pong"}],"isError":false}}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":9,"error":{"code":-32601,"message":"not found"}}`)
		}
	}))
	t.Cleanup(upstreamSrv.Close)

	tc := transport.NewClient(upstreamSrv.Client(), 5*time.Second, 1<<20)
	up := domain.MCPUpstream{
		URL:     upstreamSrv.URL,
		Headers: map[string]string{"Authorization": "Bearer upstream-secret"},
		Secrets: []string{"upstream-secret"},
	}

	tools, err := ProbeUpstream(t.Context(), tc, up)
	if err != nil || len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("ProbeUpstream tools=%+v err=%v", tools, err)
	}
	res, err := CallUpstreamTool(t.Context(), tc, up, "echo", json.RawMessage(`{"msg":"hi"}`))
	if err != nil || res != "pong" {
		t.Fatalf("CallUpstreamTool res=%q err=%v", res, err)
	}

	// ProxyHTTP strips cookies and caller auth, injects upstream auth.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer caller-bad")
	req.Header.Set("Cookie", "session=bad")
	ProxyHTTP(rec, req, upstreamSrv.Client(), up, 1<<20)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"echo"`) {
		t.Fatalf("ProxyHTTP code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Native MCP server routes.
	native := &fakeNative{ts: domain.NewToolSet(
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{Name: "ping_native", Description: "native", InputSchema: json.RawMessage(`{"type":"object"}`)},
			Handler: func(_ context.Context, _ json.RawMessage, auth domain.AuthProvider, args json.RawMessage) (string, error) {
				mat, _ := auth.Material(t.Context())
				if string(args) == `"fail"` {
					return "", errors.New("broke " + mat["tok"])
				}
				return "native-ok", nil
			},
		},
	)}
	inst := domain.Instance{ID: "disc-1", Kind: "discord"}
	auth := staticAuth{"tok": "sec-999"}

	for _, tcCase := range []struct {
		method string
		body   string
		want   string
		code   int
	}{
		{http.MethodGet, "", "", http.StatusMethodNotAllowed},
		{http.MethodDelete, "", "", http.StatusNoContent},
		{http.MethodPost, `{bad`, `-32700`, http.StatusBadRequest},
		{http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, `"protocolVersion":"2025-11-25"`, http.StatusOK},
		{http.MethodPost, `{"jsonrpc":"2.0","id":11,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`, `"protocolVersion":"2025-03-26"`, http.StatusOK},
		{http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", http.StatusAccepted},
		{http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, `{}`, http.StatusOK},
		{http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, `ping_native`, http.StatusOK},
		{http.MethodPost, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ping_native","arguments":{}}}`, `native-ok`, http.StatusOK},
		{http.MethodPost, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"ping_native","arguments":"fail"}}`, `[REDACTED]`, http.StatusOK},
		{http.MethodPost, `{"jsonrpc":"2.0","id":6,"method":"unknown"}`, `-32601`, http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(tcCase.method, "/mcp", strings.NewReader(tcCase.body))
		ServeNativeHTTP(w, r, native, &inst, auth, 1<<20)
		if w.Code != tcCase.code {
			t.Fatalf("%s %s code=%d want=%d body=%s", tcCase.method, tcCase.body, w.Code, tcCase.code, w.Body.String())
		}
		if tcCase.want != "" && !strings.Contains(w.Body.String(), tcCase.want) {
			t.Fatalf("%s body=%s missing %q", tcCase.body, w.Body.String(), tcCase.want)
		}
		if strings.Contains(w.Body.String(), "sec-999") {
			t.Fatalf("leaked secret in response: %s", w.Body.String())
		}
	}

	// Upstream error and ProxyHTTP DELETE/error paths.
	delRec := httptest.NewRecorder()
	ProxyHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/mcp", http.NoBody), upstreamSrv.Client(), up, 1<<20)
	if delRec.Code != 204 {
		t.Fatalf("ProxyHTTP delete=%d", delRec.Code)
	}
	badRec := httptest.NewRecorder()
	ProxyHTTP(badRec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")), upstreamSrv.Client(), domain.MCPUpstream{URL: "ftp://bad"}, 1<<20)
	if badRec.Code != 502 {
		t.Fatalf("ProxyHTTP bad URL=%d", badRec.Code)
	}
	if _, err := CallUpstreamTool(t.Context(), tc, up, "echo", json.RawMessage(`{bad`)); err == nil {
		t.Fatal("expected invalid arguments error")
	}
	if _, err := formatToolResult(json.RawMessage(`{"content":[{"type":"text","text":"oops"}],"isError":true}`)); err == nil {
		t.Fatal("expected isError error")
	}
	// extractRPCResponse error/SSE edge paths & upstream 500 scrubbing.
	if _, err := extractRPCResponse("application/json", []byte("")); err == nil {
		t.Fatal("expected empty body error")
	}
	if _, err := extractRPCResponse("text/event-stream", []byte("event: message\n\n")); err == nil {
		t.Fatal("expected missing RPC payload error")
	}
	badUp := up
	badUp.Headers = map[string]string{"Authorization": "Bearer wrong-tok"}
	badUp.Secrets = []string{"wrong-tok"}
	if _, err := ProbeUpstream(t.Context(), tc, badUp); err == nil || strings.Contains(err.Error(), "wrong-tok") {
		t.Fatalf("expected scrubbed auth error, got %v", err)
	}
	recProxyErr := httptest.NewRecorder()
	ProxyHTTP(recProxyErr, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)), upstreamSrv.Client(), badUp, 1<<20)
	if recProxyErr.Code != 401 {
		t.Fatalf("expected proxied 401, got %d", recProxyErr.Code)
	}

	// Zero max_mcp_body_bytes fail-fast & ServeNativeHTTP error paths.
	zeroRec := httptest.NewRecorder()
	ProxyHTTP(zeroRec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)), upstreamSrv.Client(), up, 0)
	if zeroRec.Code != 500 {
		t.Fatalf("ProxyHTTP zero maxBodyBytes=%d", zeroRec.Code)
	}
	zeroNative := httptest.NewRecorder()
	ServeNativeHTTP(zeroNative, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)), native, &inst, auth, 0)
	if zeroNative.Code != 400 {
		t.Fatalf("ServeNativeHTTP zero maxBodyBytes=%d", zeroNative.Code)
	}
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(redirSrv.Close)
	redirRec := httptest.NewRecorder()
	ProxyHTTP(redirRec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)), redirSrv.Client(), domain.MCPUpstream{URL: redirSrv.URL}, 1<<20)
	if redirRec.Code != 502 {
		t.Fatalf("ProxyHTTP redirect=%d", redirRec.Code)
	}
}

func TestAtlassianDeferredDispatchersAreHiddenAndRefused(t *testing.T) {
	t.Parallel()
	called := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"nextCursor":"page2","tools":[{"name":"discover"},{"name":"executeRead"},{"name":"getJiraIssue","annotations":{"readOnlyHint":true}}]}}`)
	}))
	t.Cleanup(upstream.Close)

	list := httptest.NewRecorder()
	ProxyHTTPWithoutDeferredDispatchers(list, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0", "id":1, "method": "tools/list"}`)), upstream.Client(), domain.MCPUpstream{URL: upstream.URL}, 1024)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), `"discover"`) || strings.Contains(list.Body.String(), `"executeRead"`) || !strings.Contains(list.Body.String(), `"getJiraIssue"`) {
		t.Fatalf("filtered list = %d %s", list.Code, list.Body.String())
	}

	if !strings.Contains(list.Body.String(), "page2") || !strings.Contains(list.Body.String(), "readOnlyHint") {
		t.Fatal("proxy dropped pagination or annotations")
	}
	for _, name := range []string{"discover", "executeRead", "executeWrite", "executeDestructive"} {
		before := called
		response := httptest.NewRecorder()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, name)
		ProxyHTTPWithoutDeferredDispatchers(response, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)), upstream.Client(), domain.MCPUpstream{URL: upstream.URL}, 1024)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"code":-32601`) || called != before {
			t.Fatalf("%s bypass = %d %s, calls %d -> %d", name, response.Code, response.Body.String(), before, called)
		}
	}

	tools := RemoveDeferredDispatchTools([]domain.ToolSpec{{Name: "discover"}, {Name: "getJiraIssue"}, {Name: "executeWrite"}})
	if len(tools) != 1 || tools[0].Name != "getJiraIssue" {
		t.Fatalf("filtered tools = %+v", tools)
	}
	sse, err := filterToolsListResponse("text/event-stream", strings.NewReader("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[{\"name\":\"discover\"},{\"name\":\"getJiraIssue\"}]}}\n\n"))
	if err != nil || strings.Contains(string(sse), `"discover"`) || !strings.Contains(string(sse), `"getJiraIssue"`) || !strings.HasPrefix(string(sse), "event: message\n") {
		t.Fatalf("filtered SSE = %q, %v", sse, err)
	}
}
