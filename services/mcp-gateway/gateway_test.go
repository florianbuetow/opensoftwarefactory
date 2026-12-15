package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var testRuntimeConfig = resolvedRuntimeConfig{
	MaxStdioMessageBytes:     16 << 20,
	MaxResponseBytes:         16 << 20,
	MaxRequestBodyBytes:      1 << 20,
	MaxBlobBytes:             2 << 20,
	ServerReadHeaderTimeout:  10 * time.Second,
	ServerIdleTimeout:        60 * time.Second,
	ServerShutdownTimeout:    10 * time.Second,
	TelemetryShutdownTimeout: 5 * time.Second,
	BlobstoreTimeout:         10 * time.Second,
	StartupWaitTimeout:       2 * time.Minute,
	StartupRetryInterval:     time.Second,
	RequestTimeout:           2 * time.Minute,
	UpstreamControlTimeout:   10 * time.Second,
	SessionCleanupTimeout:    2 * time.Second,
	StdioCancelTimeout:       100 * time.Millisecond,
	StdioStopTimeout:         2 * time.Second,
}

func TestPolicyAndConfig(t *testing.T) {
	c := Config{MCPConfig: Connection{Transport: "streamable-http", URL: "http://localhost/mcp"}, Allowlist: []string{"yes", "both"}, Denylist: []string{"no", "both"}}
	for name, want := range map[string]bool{"yes": true, "no": false, "both": false, "unspecified": false, "": false} {
		if c.allowed(name) != want {
			t.Errorf("%s", name)
		}
	}
	for _, name := range []string{"../escape", "a/b", "", ".hidden"} {
		if validateName(name) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, raw := range []string{`{}`, `{"mcpconfig":{"transport":"stdio"}}`, `{"mcpconfig":{"transport":"streamable-http","url":"file:///x"}}`, `{"mcpconfig":{"transport":"stdio","command":"x"},"allowlist":{}}`, `{"mcpconfig":{"transport":"stdio","command":"x"},"denylist":[""]}`} {
		if _, err := decodeConfig([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	c, err := decodeConfig([]byte(`{"mcpconfig":{"transport":"stdio","command":"x"}}`))
	if err != nil || c.allowed("x") {
		t.Fatal(c, err)
	}
}

func TestConfigurationFailures(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	fail := false
	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PUT":
			if fail && strings.HasSuffix(r.URL.Path, "denylist.json") {
				http.Error(w, "failed", 500)
				return
			}
			objects[r.URL.Path], _ = io.ReadAll(r.Body)
			w.WriteHeader(204)
		case "GET":
			if r.URL.Path == "/list/mcp-gateway" {
				writeJSON(w, 200, map[string]any{"directories": []string{"sample"}})
				return
			}
			b, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(404)
				return
			}
			if _, err := w.Write(b); err != nil {
				t.Error(err)
			}
		}
	}))
	defer blob.Close()
	g := newGateway(blobStore{base: blob.URL, client: blob.Client(), maxBodyBytes: testRuntimeConfig.MaxBlobBytes}, slog.Default(), &testRuntimeConfig)
	defer g.close()
	srv := httptest.NewServer(g.routes())
	defer srv.Close()
	c := Config{MCPConfig: Connection{Transport: "streamable-http", URL: "http://example.invalid/mcp"}, Allowlist: []string{"echo"}, Denylist: []string{}}
	requestJSON(t, "PUT", srv.URL+"/api/services/sample", c, 200)
	mu.Lock()
	fail = true
	mu.Unlock()
	c.Denylist = []string{"echo"}
	requestJSON(t, "PUT", srv.URL+"/api/services/sample", c, 502)
	if !g.get("sample").config.allowed("echo") {
		t.Fatal("failed save replaced runtime")
	}
	mu.Lock()
	delete(objects, "/blobs/mcp-gateway/sample/allowlist.json")
	mu.Unlock()
	g2 := newGateway(g.store, slog.Default(), &testRuntimeConfig)
	defer g2.close()
	if err := g2.load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if g2.get("sample") != nil || g2.invalid["sample"] == "" {
		t.Fatal("incomplete config activated")
	}
}

// closeResponse closes a response body and reports a close failure on the test.
// The response is nil when the request was expected to fail.
func closeResponse(t *testing.T, res *http.Response) {
	t.Helper()
	if res == nil {
		return
	}
	if err := res.Body.Close(); err != nil {
		t.Error(err)
	}
}

// closeUpstream closes an upstream and reports a close failure on the test.
func closeUpstream(t *testing.T, u upstream) {
	t.Helper()
	if err := u.Close(); err != nil {
		t.Error(err)
	}
}

// newRequest builds a request that carries a context.
func newRequest(t *testing.T, method, url string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func requestJSON(t *testing.T, method, url string, value any, status int) []byte {
	t.Helper()
	data, _ := json.Marshal(value)
	req := newRequest(t, method, url, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer closeResponse(t, res)
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != status {
		t.Fatalf("%s %s: %d want %d: %s", method, url, res.StatusCode, status, body)
	}
	return body
}

func mcpRequest(t *testing.T, url, method, name, cursor string, status int) []byte {
	t.Helper()
	init, err := initializeRequest("test-init")
	if err != nil {
		t.Fatal(err)
	}
	initReq := newRequest(t, "POST", url, bytes.NewReader(init))
	initReq.Header = protocolHeaders(true)
	initRes, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatal(err)
	}
	initBody, _ := io.ReadAll(initRes.Body)
	closeResponse(t, initRes)
	if initRes.StatusCode != http.StatusOK {
		if initRes.StatusCode == status {
			return initBody
		}
		t.Fatalf("initialize: %d", initRes.StatusCode)
	}
	session := initRes.Header.Get("Mcp-Session-Id")
	initNotif, err := initializedNotification()
	if err != nil {
		t.Fatal(err)
	}
	notify := newRequest(t, "POST", url, bytes.NewReader(initNotif))
	notify.Header = protocolHeaders(false)
	if session != "" {
		notify.Header.Set("Mcp-Session-Id", session)
	}
	notifyRes, err := http.DefaultClient.Do(notify)
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, notifyRes)
	if notifyRes.StatusCode != http.StatusAccepted {
		t.Fatalf("initialized: %d", notifyRes.StatusCode)
	}
	params := map[string]any{}
	payload := map[string]any{"jsonrpc": "2.0", "id": "connection-test", "method": method, "params": params}
	if name != "" {
		params["name"] = name
		params["arguments"] = map[string]any{"text": "hello"}
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	data, _ := json.Marshal(payload)
	req := newRequest(t, "POST", url, bytes.NewReader(data))
	req.Header = protocolHeaders(false)
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer closeResponse(t, res)
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != status {
		t.Fatalf("%s %s: %d want %d: %s", method, name, res.StatusCode, status, body)
	}
	return body
}

func buildFixture(t *testing.T, dir, target string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "server")
	cmd := exec.Command("go", "build", "-o", out, target)
	cmd.Dir = dir
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v %s", err, b)
	}
	return out
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func launch(t *testing.T, bin string, args ...string) {
	launchWithEnv(t, nil, bin, args...)
}

func launchWithEnv(t *testing.T, env []string, bin string, args ...string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var log bytes.Buffer
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
}

func waitHTTP(t *testing.T, url string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		r, err := http.DefaultClient.Do(newRequest(t, http.MethodGet, url, http.NoBody))
		if err == nil {
			closeResponse(t, r)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("server did not start: %s", url)
}

func TestGatewayRealBlobstoreAndExternalServers(t *testing.T) {
	telemetryCollector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(telemetryCollector.Close)

	blobBin := buildFixture(t, "../blobstore", ".")
	blobAddr := freeAddr(t)
	launchWithEnv(t, []string{"FACTORY_REGISTRY_KEY=fixture-registry", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=" + telemetryCollector.URL + "/v1/traces"}, blobBin, "-config", "../../infra/kubernetes/base/blobstore/config.yaml", "-addr", blobAddr, "-data", t.TempDir())
	blobURL := "http://" + blobAddr
	waitHTTP(t, blobURL+"/healthz")
	mockBin := buildFixture(t, ".", "./testdata/mock")
	mockAddr := freeAddr(t)
	launch(t, mockBin, "-http", mockAddr, "-read-header-timeout-seconds", "10")
	mockURL := "http://" + mockAddr
	waitHTTP(t, mockURL+"/calls")
	store := blobStore{base: blobURL, client: &http.Client{Timeout: 5 * time.Second}, maxBodyBytes: testRuntimeConfig.MaxBlobBytes}
	g := newGateway(store, slog.Default(), &testRuntimeConfig)
	if err := g.load(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer g.close()
	srv := httptest.NewServer(g.routes())
	defer srv.Close()
	callsFile := filepath.Join(t.TempDir(), "calls")
	connections := map[string]Connection{"http": {Transport: "streamable-http", URL: mockURL + "/mcp"}, "stdio": {Transport: "stdio", Command: mockBin, Env: map[string]string{"MOCK_CALLS_FILE": callsFile}}}
	for name, conn := range connections {
		t.Run(name, func(t *testing.T) {
			c := Config{MCPConfig: conn, Allowlist: []string{"echo", "both", "stream"}, Denylist: []string{"both", "blocked"}}
			requestJSON(t, "PUT", srv.URL+"/api/services/"+name, c, 200)
			requestJSON(t, "POST", srv.URL+"/api/services/"+name+"/test-connection", nil, 200)
			for _, file := range configFiles {
				requestJSON(t, "GET", blobURL+"/blobs/mcp-gateway/"+name+"/"+file, nil, 200)
			}
			path := srv.URL + "/mcp/" + name
			first := mcpRequest(t, path, "tools/list", "", "", 200)
			if !bytes.Contains(first, []byte(`"tools":[]`)) || !bytes.Contains(first, []byte(`"nextCursor":"page2"`)) {
				t.Fatalf("filtered pagination lost: %s", first)
			}
			second := mcpRequest(t, path, "tools/list", "", "page2", 200)
			if bytes.Contains(second, []byte(`"name":"both"`)) {
				t.Fatal(string(second))
			}
			for _, denied := range []string{"both", "blocked", "unlisted"} {
				mcpRequest(t, path, "tools/call", denied, "", 403)
			}
			result := mcpRequest(t, path, "tools/call", "echo", "", 200)
			if !bytes.Contains(result, []byte(`"structuredContent":{"text":"hello"}`)) {
				t.Fatal(string(result))
			}
			mcpRequest(t, path, "resources/list", "", "", 400)
			old := g.get(name).upstream
			c.Denylist = append(c.Denylist, "echo")
			requestJSON(t, "PUT", srv.URL+"/api/services/"+name, c, 200)
			if old != g.get(name).upstream {
				t.Fatal("policy update replaced transport")
			}
			mcpRequest(t, path, "tools/call", "echo", "", 403)
		})
	}
	// Only permitted calls reached either external server.
	calls := requestJSON(t, "GET", mockURL+"/calls", nil, 200)
	if string(bytes.TrimSpace(calls)) != `["echo"]` {
		t.Fatal(string(calls))
	}
	data, err := os.ReadFile(filepath.Clean(callsFile))
	if err != nil || string(data) != "echo\n" {
		t.Fatalf("stdio calls %q: %v", data, err)
	}
	// Persisted deny policies are in force after recreating the gateway runtime.
	g2 := newGateway(store, slog.Default(), &testRuntimeConfig)
	if err := g2.load(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer g2.close()
	srv2 := httptest.NewServer(g2.routes())
	defer srv2.Close()
	for name := range connections {
		mcpRequest(t, srv2.URL+"/mcp/"+name, "tools/call", "echo", "", 403)
		requestJSON(t, "DELETE", srv2.URL+"/api/services/"+name, nil, 204)
		mcpRequest(t, srv2.URL+"/mcp/"+name, "tools/list", "", "", 404)
	}
}

func TestSSEFilteringAndIncrementalDelivery(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := fmt.Fprintln(w, `data: {"jsonrpc":"2.0","id":"connection-test","result":{"tools":[{"name":"echo"},{"name":"blocked"}],"nextCursor":"next"}}`); err != nil {
			t.Error(err)
		}
		if _, err := fmt.Fprintln(w); err != nil {
			t.Error(err)
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		select {
		case <-done:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	u, err := newUpstream(&Connection{Transport: "streamable-http", URL: up.URL}, &testRuntimeConfig)
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(blobStore{}, slog.Default(), &testRuntimeConfig)
	g.entries["test"] = &entry{config: Config{Allowlist: []string{"echo"}}, upstream: u}
	defer g.close()
	srv := httptest.NewServer(g.routes())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	payload := []byte(`{"jsonrpc":"2.0","id":"connection-test","method":"tools/list","params":{}}`)
	req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/mcp/test", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = protocolHeaders(false)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer closeResponse(t, res)
	result, err := readRPCResponse(res, json.RawMessage(`"connection-test"`), testRuntimeConfig.MaxResponseBytes)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(result["tools"], []byte("blocked")) || !bytes.Contains(result["tools"], []byte("echo")) {
		t.Fatal(string(result["tools"]))
	}
}

func TestRequestValidation(t *testing.T) {
	data := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	h := protocolHeaders(false)
	if _, _, err := parseRequest(data, h); err != nil {
		t.Fatal(err)
	}
	h = protocolHeaders(false)
	h.Set("MCP-Protocol-Version", "2025-06-18")
	if _, _, err := parseRequest(data, h); err == nil {
		t.Fatal("accepted wrong version")
	}
	if _, _, err := parseRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28"}}`), protocolHeaders(true)); err == nil {
		t.Fatal("accepted modern initialize")
	}
}

func TestProxyLogsCorrelatedToolOutcomeWithoutArguments(t *testing.T) {
	var upstreamHeaders http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"private failure detail"}]}}`); err != nil {
			t.Error(err)
		}
	}))
	defer up.Close()
	u, err := newUpstream(&Connection{Transport: "streamable-http", URL: up.URL}, &testRuntimeConfig)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	g := newGateway(blobStore{}, slog.New(slog.NewJSONHandler(&logs, nil)), &testRuntimeConfig)
	g.entries["docs"] = &entry{config: Config{Allowlist: []string{"lookup"}}, upstream: u}
	defer g.close()
	srv := httptest.NewServer(g.routes())
	defer srv.Close()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup","arguments":{"secret":"do not log"}}}`
	req := newRequest(t, http.MethodPost, srv.URL+"/mcp/docs", strings.NewReader(body))
	req.Header = protocolHeaders(false)
	req.Header.Set("Traceparent", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01")
	req.Header.Set("X-Trace-Id", "0123456789abcdef0123456789abcdef")
	req.Header.Set("X-Step-Id", "research")
	req.Header.Set("X-Agent-Ref", "test/mcp@v1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	if upstreamHeaders.Get("Traceparent") != req.Header.Get("Traceparent") || upstreamHeaders.Get("X-Trace-Id") != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("correlation not forwarded: %v", upstreamHeaders)
	}
	line := logs.String()
	for _, want := range []string{`"service":"docs"`, `"method":"tools/call"`, `"tool":"lookup"`, `"outcome":"error"`, `"step":"research"`, `"agent":"test/mcp@v1"`, `"trace_id":"0123456789abcdef0123456789abcdef"`, `"span_id":"0123456789abcdef"`} {
		if !strings.Contains(line, want) {
			t.Errorf("log missing %s: %s", want, line)
		}
	}
	for _, secret := range []string{"do not log", "private failure detail"} {
		if strings.Contains(line, secret) {
			t.Errorf("log leaked %q: %s", secret, line)
		}
	}
}

func TestResponseOutcome(t *testing.T) {
	for _, test := range []struct{ body, method, outcome string }{
		{`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`, "tools/call", "success"},
		{`{"jsonrpc":"2.0","id":1,"result":{"isError":true}}`, "tools/call", "error"},
		{`{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"failed"}}`, "tools/list", "error"},
	} {
		got, _ := responseOutcome([]byte(test.body), test.method)
		if got != test.outcome {
			t.Errorf("%s: got %s want %s", test.body, got, test.outcome)
		}
	}
}

func TestResponseOutcomeDoesNotLogJSONRPCMessage(t *testing.T) {
	outcome, detail := responseOutcome([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"token secret-value rejected"}}`), "tools/call")
	if outcome != "error" || detail != "JSON-RPC error -32000" {
		t.Fatalf("outcome/detail = %q / %q", outcome, detail)
	}
	if strings.Contains(detail, "secret-value") {
		t.Fatalf("JSON-RPC response message leaked into log detail: %q", detail)
	}
}

func TestHTTPGatewayForwardsAndClosesSession(t *testing.T) {
	var deleted bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if r.Header.Get("Mcp-Session-Id") != "s1" {
				t.Fatalf("delete session %q", r.Header.Get("Mcp-Session-Id"))
			}
			deleted = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			t.Fatalf("method %s", r.Method)
		}
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == methodInitialize {
			w.Header().Set("Mcp-Session-Id", "s1")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "test-init", "result": map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}}})
			return
		}
		if r.Header.Get("MCP-Protocol-Version") != protocolVersion || r.Header.Get("Mcp-Session-Id") != "s1" {
			t.Fatalf("missing legacy session/header")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer upstream.Close()
	u, err := newUpstream(&Connection{Transport: "streamable-http", URL: upstream.URL}, &testRuntimeConfig)
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(blobStore{}, slog.New(slog.DiscardHandler), &testRuntimeConfig)
	g.entries["remote"] = &entry{config: Config{MCPConfig: Connection{Transport: "streamable-http", URL: upstream.URL}}, upstream: u}
	defer g.close()
	srv := httptest.NewServer(g.routes())
	defer srv.Close()
	init, err := initializeRequest("test-init")
	if err != nil {
		t.Fatal(err)
	}
	req := newRequest(t, http.MethodPost, srv.URL+"/mcp/remote", bytes.NewReader(init))
	req.Header = protocolHeaders(true)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, res)
	if res.Header.Get("Mcp-Session-Id") != "s1" {
		t.Fatal("session was not returned")
	}
	closeReq := newRequest(t, http.MethodDelete, srv.URL+"/mcp/remote", http.NoBody)
	closeReq.Header.Set("Mcp-Session-Id", "s1")
	closeRes, err := http.DefaultClient.Do(closeReq)
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, closeRes)
	if closeRes.StatusCode != http.StatusNoContent || !deleted {
		t.Fatalf("delete status=%d deleted=%v", closeRes.StatusCode, deleted)
	}
	getRes, err := http.DefaultClient.Do(newRequest(t, http.MethodGet, srv.URL+"/mcp/remote", http.NoBody))
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, getRes)
	if getRes.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status %d", getRes.StatusCode)
	}
}

type errCloser struct {
	io.Reader
	err error
}

func (e errCloser) Close() error { return e.err }

type stubUpstream struct {
	roundTrip func(context.Context, []byte, http.Header) (*http.Response, error)
	del       func(context.Context, http.Header) (*http.Response, error)
	closed    bool
}

func (s *stubUpstream) RoundTrip(ctx context.Context, body []byte, h http.Header) (*http.Response, error) {
	return s.roundTrip(ctx, body, h)
}

func (s *stubUpstream) Delete(ctx context.Context, h http.Header) (*http.Response, error) {
	return s.del(ctx, h)
}

func (s *stubUpstream) Close() error {
	s.closed = true
	return nil
}

func TestConfigValidationAndNewUpstreamEdgeCases(t *testing.T) {
	cases := []string{
		`{"mcpconfig":{"transport":"streamable-http","url":"http://example.com/mcp","command":"x"}}`,
		`{"mcpconfig":{"transport":"streamable-http","url":"http://example.com/mcp#frag"}}`,
		`{"mcpconfig":{"transport":"stdio","command":"x","url":"http://example.com"}}`,
		`{"mcpconfig":{"transport":"stdio","command":"x","args":["bad\u0000arg"]}}`,
		`{"mcpconfig":{"transport":"stdio","command":"x","env":{"":"val"}}}`,
		`{"mcpconfig":{"transport":"stdio","command":"x","env":{"A=B":"val"}}}`,
		`{"mcpconfig":{"transport":"stdio","command":"x","env":{"A":"bad\u0000val"}}}`,
	}
	for _, raw := range cases {
		if _, err := decodeConfig([]byte(raw)); err == nil {
			t.Errorf("accepted invalid config: %s", raw)
		}
	}
	if _, err := newUpstream(&Connection{Transport: "unknown"}, &testRuntimeConfig); err == nil {
		t.Fatal("expected error for unknown transport")
	}
}

func TestGatewayReadHealthSaveAndRemoveErrors(t *testing.T) {
	var failDelete bool
	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			w.WriteHeader(http.StatusNoContent)
		case http.MethodDelete:
			if failDelete {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer blob.Close()

	g := newGateway(blobStore{base: blob.URL, client: blob.Client(), maxBodyBytes: testRuntimeConfig.MaxBlobBytes}, slog.New(slog.DiscardHandler), &testRuntimeConfig)
	oldUp := &stubUpstream{}
	g.entries["svc"] = &entry{
		config:   Config{MCPConfig: Connection{Transport: "streamable-http", URL: "http://old.invalid/mcp"}, Allowlist: []string{"echo"}, Denylist: []string{}},
		upstream: oldUp,
	}
	g.invalid["broken"] = "missing allowlist.json"
	defer g.close()

	h := g.routes()

	// Health check.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", http.NoBody))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("healthz = %d %s", rec.Code, rec.Body.String())
	}

	// Read existing, invalid, and missing services.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/services/svc", http.NoBody))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"echo"`) {
		t.Fatalf("read existing = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/services/broken", http.NoBody))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "configuration unavailable") {
		t.Fatalf("read invalid = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/services/missing", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("read missing = %d %s", rec.Code, rec.Body.String())
	}

	// Save with invalid name and invalid body.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/services/.bad", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("save invalid name = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/services/svc", strings.NewReader(`not-json`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("save invalid body = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	bareAuthPayload := `{"mcpconfig":{"transport":"streamable-http","url":"http://new.invalid/mcp","headers":{"Authorization":"Basic ${API_TOKEN}"},"api_token":"raw-token"}}`
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/services/svc", strings.NewReader(bareAuthPayload)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "requires a username or account email") || oldUp.closed {
		t.Fatalf("saving a raw Basic auth token without a username = %d %s", rec.Code, rec.Body.String())
	}

	// Save with changed MCPConfig replaces and closes the old upstream.
	updated := `{"mcpconfig":{"transport":"streamable-http","url":"http://new.invalid/mcp"},"allowlist":["echo"],"denylist":[]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/services/svc", strings.NewReader(updated)))
	if rec.Code != http.StatusOK || !oldUp.closed {
		t.Fatalf("save changed upstream = %d closed=%v", rec.Code, oldUp.closed)
	}

	// Remove with invalid name and store failure.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/services/.bad", http.NoBody))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("remove invalid name = %d", rec.Code)
	}
	failDelete = true
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/services/svc", http.NoBody))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("remove store failure = %d", rec.Code)
	}

	// Test-connection for missing service.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/services/missing/test-connection", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("test-connection missing = %d", rec.Code)
	}

	// closeResponse logs close error without panicking.
	g.closeResponse(&http.Response{Body: errCloser{Reader: strings.NewReader(""), err: fmt.Errorf("close boom")}}, "svc")
}

func TestProxyErrorResponsesAndCloseSession(t *testing.T) {
	var roundTripResp *http.Response
	var roundTripErr error
	var deleteResp *http.Response
	var deleteErr error

	g := newGateway(blobStore{}, slog.New(slog.DiscardHandler), &testRuntimeConfig)
	g.entries["svc"] = &entry{
		config: Config{Allowlist: []string{"echo"}},
		upstream: &stubUpstream{
			roundTrip: func(context.Context, []byte, http.Header) (*http.Response, error) {
				return roundTripResp, roundTripErr
			},
			del: func(context.Context, http.Header) (*http.Response, error) {
				return deleteResp, deleteErr
			},
		},
	}
	h := g.routes()

	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp/svc", strings.NewReader(body))
		req.Header = protocolHeaders(false)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Upstream HTTP 503 copies status, Content-Type, Retry-After, and body.
	roundTripResp = &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Content-Type": {"text/plain"}, "Retry-After": {"12"}},
		Body:       io.NopCloser(strings.NewReader("overloaded")),
	}
	rec := call(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "12" || rec.Header().Get("Content-Type") != "text/plain" || rec.Body.String() != "overloaded" {
		t.Fatalf("503 copy = %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}

	// Unsupported upstream Content-Type -> 502.
	roundTripResp = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/plain"}},
		Body:       io.NopCloser(strings.NewReader("plain")),
	}
	rec = call(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unsupported content-type = %d", rec.Code)
	}

	// Upstream RoundTrip error -> 502.
	roundTripResp, roundTripErr = nil, fmt.Errorf("dial failed")
	rec = call(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("roundTrip error = %d", rec.Code)
	}

	// closeSession: missing service (404), upstream error (502), upstream 405 (405), upstream 503 (503).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/mcp/missing", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("closeSession missing = %d", rec.Code)
	}
	deleteResp, deleteErr = nil, fmt.Errorf("network down")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/mcp/svc", http.NoBody))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("closeSession error = %d", rec.Code)
	}
	deleteResp, deleteErr = &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/mcp/svc", http.NoBody))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("closeSession 405 = %d", rec.Code)
	}
	deleteResp = &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Content-Type": {"application/json"}, "Retry-After": {"5"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":"busy"}`)),
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/mcp/svc", http.NoBody))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("closeSession 503 = %d %v", rec.Code, rec.Header())
	}
}

func TestParseRequestFilterAndRPCEdgeCases(t *testing.T) {
	badRequests := []struct {
		hdr  http.Header
		body string
	}{
		{protocolHeaders(false), `not-json`},
		{protocolHeaders(false), `{"jsonrpc":"1.0","id":1,"method":"tools/list"}`},
		{protocolHeaders(false), `{"jsonrpc":"2.0","method":"tools/list"}`},
		{protocolHeaders(false), `{"jsonrpc":"2.0","id":null,"method":"tools/list"}`},
		{protocolHeaders(false), `{"jsonrpc":"2.0","id":true,"method":"tools/list"}`},
		{http.Header{"Mcp-Protocol-Version": {"wrong"}}, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + protocolVersion + `"}}`},
		{protocolHeaders(false), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`},
	}
	for _, tc := range badRequests {
		if _, _, err := parseRequest([]byte(tc.body), tc.hdr); err == nil {
			t.Errorf("parseRequest accepted %s", tc.body)
		}
	}

	// rpcError with invalid raw ID substitutes null.
	rec := httptest.NewRecorder()
	rpcError(rec, http.StatusBadRequest, -32600, json.RawMessage(`{bad`), fmt.Errorf("bad"))
	if !strings.Contains(rec.Body.String(), `"id":null`) {
		t.Fatalf("rpcError = %s", rec.Body.String())
	}

	// filterResponse edge cases.
	req := rpcRequest{Method: methodToolsList, ID: json.RawMessage(`1`)}
	cfg := &Config{Allowlist: []string{"echo"}}
	for _, bad := range []string{
		`not-json`,
		`{"jsonrpc":"1.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}`,
		`{"jsonrpc":"2.0","id":1}`,
	} {
		if _, err := filterResponse([]byte(bad), req, cfg); err == nil {
			t.Errorf("filterResponse accepted %s", bad)
		}
	}
	if out, err := filterResponse([]byte(`{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`), req, cfg); err != nil || out == nil {
		t.Fatalf("progress notification: %s %v", out, err)
	}
	if out, err := filterResponse([]byte(`{"jsonrpc":"2.0","method":"notifications/other","params":{}}`), req, cfg); err != nil || out != nil {
		t.Fatalf("other notification: %s %v", out, err)
	}
	if out, err := filterResponse([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"err"}}`), req, cfg); err != nil || out == nil {
		t.Fatalf("error passthrough: %s %v", out, err)
	}

	// filterSSE with no data lines passes lines through; non-progress notification returns nil.
	if lines, err := filterSSE([]string{": keepalive"}, req, cfg); err != nil || len(lines) != 1 {
		t.Fatalf("filterSSE comment: %v %v", lines, err)
	}
	if lines, err := filterSSE([]string{`data: {"jsonrpc":"2.0","method":"notifications/other"}`}, req, cfg); err != nil || lines != nil {
		t.Fatalf("filterSSE dropped notification: %v %v", lines, err)
	}

	// validateInitialize invalid capabilities shapes.
	if err := validateInitialize(map[string]json.RawMessage{"protocolVersion": json.RawMessage(`"` + protocolVersion + `"`), "capabilities": json.RawMessage(`"bad"`)}); err == nil {
		t.Fatal("accepted non-object capabilities")
	}
	if err := validateInitialize(map[string]json.RawMessage{"protocolVersion": json.RawMessage(`"` + protocolVersion + `"`), "capabilities": json.RawMessage(`{"tools":"bad"}`)}); err == nil {
		t.Fatal("accepted non-object tools capability")
	}

	// readRPCResponse error cases.
	if _, err := readRPCResponse(&http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, json.RawMessage(`1`), testRuntimeConfig.MaxResponseBytes); err == nil {
		t.Fatal("accepted HTTP 500")
	}
	if _, err := readRPCResponse(&http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"error":{"code":-1}}`))}, json.RawMessage(`1`), testRuntimeConfig.MaxResponseBytes); err == nil {
		t.Fatal("accepted JSON-RPC error")
	}
	if _, err := readRPCResponse(&http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":2,"result":{}}`))}, json.RawMessage(`1`), testRuntimeConfig.MaxResponseBytes); err == nil {
		t.Fatal("accepted missing matching id")
	}
	if got, _ := responseOutcome([]byte(`not-json`), methodToolsCall); got != outcomeError {
		t.Fatalf("invalid json outcome = %s", got)
	}
}

func TestInitTelemetry(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if _, err := initTelemetry(context.Background(), "mcp-gateway-test"); err == nil {
		t.Fatal("expected error for empty OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	shutdown, err := initTelemetry(context.Background(), "mcp-gateway-test")
	if err != nil {
		t.Fatalf("configured telemetry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = shutdown(ctx)
}

func TestListUpstreamToolsReturnsUnfilteredWithStatus(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct {
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case methodInitialize:
			w.Header().Set("Mcp-Session-Id", "sess-1")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}}`, req.ID)
		case methodInitialized:
			w.WriteHeader(http.StatusAccepted)
		case methodToolsList:
			if req.Params["cursor"] == "p2" {
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"zeta","description":"Unlisted tool"}]}}`, req.ID)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"echo","description":"Allowed"},{"name":"drop","description":"Denied"}],"nextCursor":"p2"}}`, req.ID)
		}
	}))
	defer up.Close()
	u, err := newUpstream(&Connection{Transport: "streamable-http", URL: up.URL}, &testRuntimeConfig)
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(blobStore{}, slog.New(slog.DiscardHandler), &testRuntimeConfig)
	g.entries["ext"] = &entry{config: Config{Allowlist: []string{"echo", "drop"}, Denylist: []string{"drop"}}, upstream: u}
	defer g.close()
	srv := httptest.NewServer(g.routes())
	defer srv.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/api/services/ext/tools", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer closeResponse(t, res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	var payload struct {
		Tools []upstreamTool `json:"tools"`
	}
	if decodeErr := json.NewDecoder(res.Body).Decode(&payload); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	want := map[string]string{"drop": "denied", "echo": "allowed", "zeta": "unlisted"}
	if len(payload.Tools) != len(want) {
		t.Fatalf("tools = %+v", payload.Tools)
	}
	for _, tool := range payload.Tools {
		if want[tool.Name] != tool.Status {
			t.Fatalf("tool %q status = %q, want %q", tool.Name, tool.Status, want[tool.Name])
		}
	}
	missingReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/api/services/nope/tools", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	missing, err := http.DefaultClient.Do(missingReq)
	if err != nil {
		t.Fatal(err)
	}
	defer closeResponse(t, missing)
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("missing status = %d, want 404", missing.StatusCode)
	}
}

func TestGitHubMCPAllowlistAndDenylist(t *testing.T) {
	var called []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc map[string]any
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		id := rpc["id"]
		switch rpc["method"] {
		case methodInitialize:
			writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeJSON(w, 200, map[string]any{
				"jsonrpc": "2.0", "id": id,
				"result": map[string]any{"tools": []map[string]any{
					{"name": "get_issue"},
					{"name": "create_issue"},
					{"name": "merge_pull_request"},
					{"name": "delete_file"},
				}},
			})
		case methodToolsCall:
			params, _ := rpc["params"].(map[string]any)
			name, _ := params["name"].(string)
			called = append(called, name)
			writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": name}}}})
		default:
			writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
		}
	}))
	defer up.Close()

	u, err := newUpstream(&Connection{Transport: "streamable-http", URL: up.URL}, &testRuntimeConfig)
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(blobStore{}, slog.New(slog.DiscardHandler), &testRuntimeConfig)
	g.entries["github-claims"] = &entry{
		config: Config{
			Allowlist: []string{"get_issue", "create_issue"},
			Denylist:  []string{"merge_pull_request", "delete_file"},
		},
		upstream: u,
	}
	defer g.close()
	srv := httptest.NewServer(g.routes())
	defer srv.Close()

	rpc := func(body string, withProto bool) (int, map[string]any) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/mcp/github-claims", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if withProto {
			req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer closeResponse(t, resp)
		if resp.StatusCode == http.StatusAccepted {
			return resp.StatusCode, nil
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	st, initRes := rpc(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`, false)
	if st != 200 || initRes["error"] != nil {
		t.Fatalf("initialize status=%d body=%v", st, initRes)
	}
	st, _ = rpc(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, true)
	if st != 202 {
		t.Fatalf("initialized status=%d", st)
	}

	st, listed := rpc(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, true)
	if st != 200 {
		t.Fatalf("tools/list status=%d body=%v", st, listed)
	}
	resultMap, ok := listed["result"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected tools/list result: %T", listed["result"])
	}
	tools, ok := resultMap["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("expected 2 filtered tools, got %v", resultMap["tools"])
	}

	for _, blocked := range []string{"merge_pull_request", "delete_file"} {
		blockedStatus, body := rpc(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q}}`, blocked), true)
		if blockedStatus != 403 && body["error"] == nil {
			t.Fatalf("blocked tool %s unexpectedly succeeded: status=%d body=%v", blocked, blockedStatus, body)
		}
	}
	if len(called) != 0 {
		t.Fatalf("blocked tools reached upstream: %v", called)
	}

	st, okRes := rpc(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_issue"}}`, true)
	if st != 200 || okRes["error"] != nil || len(called) != 1 || called[0] != "get_issue" {
		t.Fatalf("allowed tool failed: status=%d body=%v called=%v", st, okRes, called)
	}
}
