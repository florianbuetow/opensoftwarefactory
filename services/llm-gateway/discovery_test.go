package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDiscoveryMetadataAndMerge(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case modelsPath:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"data": [
					{
						"id": "meta-llama-3.1-8b-instruct",
						"display_name": "Llama 3.1 8B Instruct",
						"owned_by": "llama",
						"quantization": {"name": "Q4_K_M"},
						"params_string": "8B",
						"max_context_length": 131072,
						"format": "gguf",
						"supported_parameters": ["tools"]
					},
					{
						"id": "qwen/qwen3.6-35b-a3b",
						"display_name": "Qwen 3.6 35B A3B",
						"architecture": "qwen3",
						"quantization": "4bit",
						"format": "mlx",
						"max_context_length": 262144
					}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer local.Close()

	openRouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer or-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"data": [
				{
					"id": "nvidia/nemotron-3-ultra:free",
					"name": "NVIDIA: Nemotron 3 Ultra (free)",
					"context_length": 131072,
					"architecture": {"tokenizer": "Other", "input_modalities": ["text", "image"]},
					"pricing": {"prompt": "0", "completion": "0"},
					"top_provider": {"context_length": 131072, "max_completion_tokens": 16384},
					"supported_parameters": ["tools", "reasoning"]
				},
				{
					"id": "anthropic/claude-sonnet-4.6",
					"name": "Claude Sonnet 4.6",
					"context_length": 200000,
					"pricing": {"prompt": "0.000003", "completion": "0.000015"},
					"supported_parameters": ["tools", "structured_outputs"]
				}
			]
		}`)
	}))
	defer openRouter.Close()

	c := Config{
		Transport:        testTransportConfig(),
		Timeouts:         testTimeoutsConfig(),
		Limits:           testLimitsConfig(),
		UsageReplayLimit: new(100),
		Providers: []Provider{
			{
				Name: "local", BaseURL: local.URL + "/v1", Auth: Auth{Type: "none"}, Streaming: true,
				Models: map[string]string{
					"meta-llama-3.1-8b-instruct": "meta-llama-3.1-8b-instruct",
					"small":                      "qwen3-0.6b-mlx",
				},
			},
			{
				Name: "openrouter", BaseURL: openRouter.URL + "/api/v1", Auth: Auth{Type: authBearer, Token: "or-secret"}, Streaming: true,
				Models: map[string]string{"nvidia/nemotron-3-ultra:free": "nvidia/nemotron-3-ultra:free"},
			},
		},
	}
	g, err := newGateway(&c, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.transport.CloseIdleConnections)

	// GET /api/providers omits secrets.
	provRec := httptest.NewRecorder()
	g.ServeHTTP(provRec, httptest.NewRequest(http.MethodGet, "/api/providers", http.NoBody))
	if provRec.Code != http.StatusOK || strings.Contains(provRec.Body.String(), "or-secret") {
		t.Fatalf("providers status=%d body=%s", provRec.Code, provRec.Body.String())
	}
	var provBody struct {
		Providers []ProviderSummary `json:"providers"`
	}
	if err := json.Unmarshal(provRec.Body.Bytes(), &provBody); err != nil {
		t.Fatal(err)
	}
	if len(provBody.Providers) != 2 || provBody.Providers[0].Name != "local" || provBody.Providers[1].AuthType != authBearer {
		t.Fatalf("unexpected providers: %+v", provBody.Providers)
	}

	// OpenAI /v1/models discovery enriches metadata and merges configured models.
	localRec := httptest.NewRecorder()
	g.ServeHTTP(localRec, httptest.NewRequest(http.MethodGet, "/api/providers/local/models", http.NoBody))
	if localRec.Code != http.StatusOK {
		t.Fatalf("local discovery status=%d body=%s", localRec.Code, localRec.Body.String())
	}
	var localResp struct {
		DiscoveryError string            `json:"discovery_error"`
		Models         []DiscoveredModel `json:"models"`
	}
	if err := json.Unmarshal(localRec.Body.Bytes(), &localResp); err != nil {
		t.Fatal(err)
	}
	if localResp.DiscoveryError != "" || len(localResp.Models) != 3 {
		t.Fatalf("local resp = %+v", localResp)
	}
	var llama, qwen, small DiscoveredModel
	for _, m := range localResp.Models {
		switch m.ID {
		case "meta-llama-3.1-8b-instruct":
			llama = m
		case "qwen/qwen3.6-35b-a3b":
			qwen = m
		case "qwen3-0.6b-mlx":
			small = m
		}
	}
	if !llama.Enabled || !llama.Available || llama.Family != "llama" || llama.Version != "3.1" || llama.Parameters != "8B" || llama.Quantization != "Q4_K_M" || llama.ContextWindow != 131072 {
		t.Fatalf("llama metadata = %+v", llama)
	}
	if qwen.Enabled || !qwen.Available || qwen.Parameters != "35B-A3B" || qwen.Version != "3.6" || qwen.Format != "mlx" || qwen.ContextWindow != 262144 {
		t.Fatalf("qwen metadata = %+v", qwen)
	}
	if !small.Enabled || !small.Configured || small.Available || small.Alias != "small" {
		t.Fatalf("small static alias = %+v", small)
	}

	// OpenRouter discovery parses pricing, free flag, capabilities, context window, and omits tokens.
	orRec := httptest.NewRecorder()
	g.ServeHTTP(orRec, httptest.NewRequest(http.MethodGet, "/api/providers/openrouter/models", http.NoBody))
	if orRec.Code != http.StatusOK || strings.Contains(orRec.Body.String(), "or-secret") {
		t.Fatalf("openrouter discovery status=%d body=%s", orRec.Code, orRec.Body.String())
	}
	var orResp struct {
		Models []DiscoveredModel `json:"models"`
	}
	if err := json.Unmarshal(orRec.Body.Bytes(), &orResp); err != nil {
		t.Fatal(err)
	}
	if len(orResp.Models) != 2 {
		t.Fatalf("openrouter models = %+v", orResp.Models)
	}
	freeModel := orResp.Models[0]
	if !freeModel.Enabled || !freeModel.Free || freeModel.Pricing != "Free" || freeModel.Family != "nvidia" || freeModel.ContextWindow != 131072 || freeModel.MaxOutputTokens != 16384 {
		t.Fatalf("freeModel = %+v", freeModel)
	}
	paidModel := orResp.Models[1]
	if paidModel.Enabled || paidModel.Free || paidModel.Pricing != "$3 / $15 / 1M" || paidModel.Version != "4.6" || paidModel.ContextWindow != 200000 {
		t.Fatalf("paidModel = %+v", paidModel)
	}
}

func TestProviderSelectionPersistenceAndRouting(t *testing.T) {
	var chatModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case modelsPath:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"m1"},{"id":"m2"}]}`)
		case chatCompletionsPath:
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			chatModel = body.Model
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	var mu sync.Mutex
	blobs := make(map[string][]byte)
	blobSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/measurements/") {
			w.WriteHeader(http.StatusCreated)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/blobs/")
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			data, ok := blobs[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
		case http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			blobs[key] = data
			w.WriteHeader(http.StatusNoContent)
		case http.MethodDelete:
			delete(blobs, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer blobSrv.Close()

	makeGateway := func() *Gateway {
		c := Config{
			Transport:        testTransportConfig(),
			Timeouts:         testTimeoutsConfig(),
			Limits:           testLimitsConfig(),
			UsageReplayLimit: new(100),
			BlobstoreURL:     blobSrv.URL,
			EvaluationURL:    blobSrv.URL,
			Providers: []Provider{
				{Name: "p1", BaseURL: upstream.URL + "/v1", Auth: Auth{Type: "none"}, Models: map[string]string{"m1": "m1"}},
				{Name: "p2", BaseURL: upstream.URL + "/v1", Auth: Auth{Type: "none"}, Models: map[string]string{"other": "other"}},
			},
		}
		g, err := newGateway(&c, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(g.transport.CloseIdleConnections)
		return g
	}

	g := makeGateway()

	// Duplicate alias across providers is rejected with 409.
	dupRec := httptest.NewRecorder()
	g.ServeHTTP(dupRec, httptest.NewRequest(http.MethodPut, "/api/providers/p1/models", strings.NewReader(`{"models":{"other":"m2"}}`)))
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate alias status=%d body=%s", dupRec.Code, dupRec.Body.String())
	}

	// Switch p1 from m1 to m2.
	putRec := httptest.NewRecorder()
	g.ServeHTTP(putRec, httptest.NewRequest(http.MethodPut, "/api/providers/p1/models", strings.NewReader(`{"models":{"m2":"m2"}}`)))
	if putRec.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", putRec.Code, putRec.Body.String())
	}

	// /v1/models now lists m2 (and other), not m1.
	listRec := httptest.NewRecorder()
	g.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, modelsPath, http.NoBody))
	if !strings.Contains(listRec.Body.String(), `"id":"m2"`) || strings.Contains(listRec.Body.String(), `"id":"m1"`) {
		t.Fatalf("models after save = %s", listRec.Body.String())
	}

	// Chat routing uses m2 and rejects m1.
	m1Rec := httptest.NewRecorder()
	g.ServeHTTP(m1Rec, httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(`{"model":"m1","messages":[]}`)))
	if m1Rec.Code != http.StatusNotFound {
		t.Fatalf("unchecked m1 status=%d", m1Rec.Code)
	}
	m2Rec := httptest.NewRecorder()
	g.ServeHTTP(m2Rec, httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(`{"model":"m2","messages":[]}`)))
	if m2Rec.Code != http.StatusOK || chatModel != "m2" {
		t.Fatalf("checked m2 status=%d model=%q", m2Rec.Code, chatModel)
	}

	// A fresh gateway instance restores the saved selection from Blobstore.
	restarted := makeGateway()
	if err := restarted.waitForSelections(context.Background()); err != nil {
		t.Fatal(err)
	}
	restartedList := httptest.NewRecorder()
	restarted.ServeHTTP(restartedList, httptest.NewRequest(http.MethodGet, modelsPath, http.NoBody))
	if !strings.Contains(restartedList.Body.String(), `"id":"m2"`) || strings.Contains(restartedList.Body.String(), `"id":"m1"`) {
		t.Fatalf("restarted models = %s", restartedList.Body.String())
	}

	// A new model alias added to config.yaml becomes active alongside the saved selection,
	// while m1 (explicitly disabled when saving the selection) remains disabled.
	withNewAlias := Config{
		Transport:        testTransportConfig(),
		Timeouts:         testTimeoutsConfig(),
		Limits:           testLimitsConfig(),
		UsageReplayLimit: new(100),
		BlobstoreURL:     blobSrv.URL,
		EvaluationURL:    blobSrv.URL,
		Providers: []Provider{
			{Name: "p1", BaseURL: upstream.URL + "/v1", Auth: Auth{Type: "none"}, Models: map[string]string{"m1": "m1", "test-default": "m2"}},
			{Name: "p2", BaseURL: upstream.URL + "/v1", Auth: Auth{Type: "none"}, Models: map[string]string{"other": "other"}},
		},
	}
	reloaded, err := newGateway(&withNewAlias, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reloaded.transport.CloseIdleConnections)
	if err := reloaded.waitForSelections(context.Background()); err != nil {
		t.Fatal(err)
	}
	aliasRec := httptest.NewRecorder()
	reloaded.ServeHTTP(aliasRec, httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(`{"model":"test-default","messages":[]}`)))
	if aliasRec.Code != http.StatusOK || chatModel != "m2" {
		t.Fatalf("config alias status=%d model=%q", aliasRec.Code, chatModel)
	}
	disabledRec := httptest.NewRecorder()
	reloaded.ServeHTTP(disabledRec, httptest.NewRequest(http.MethodPost, chatCompletionsPath, strings.NewReader(`{"model":"m1","messages":[]}`)))
	if disabledRec.Code != http.StatusNotFound {
		t.Fatalf("disabled m1 unexpectedly re-enabled: status=%d", disabledRec.Code)
	}
}

func TestProviderEndpointsValidationAndErrors(t *testing.T) {
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"bad key"}`)
	}))
	defer errSrv.Close()

	c := Config{
		Transport:        testTransportConfig(),
		Timeouts:         testTimeoutsConfig(),
		Limits:           testLimitsConfig(),
		UsageReplayLimit: new(100),
		BlobstoreURL:     errSrv.URL,
		Providers:        []Provider{{Name: "p1", BaseURL: errSrv.URL, Auth: Auth{Type: "none"}, Models: map[string]string{"m1": "m1"}}},
	}
	g, err := newGateway(&c, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.transport.CloseIdleConnections)

	cases := []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/api/providers", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/providers?x=1", "", http.StatusBadRequest},
		{http.MethodGet, "/api/providers/p1/other", "", http.StatusNotFound},
		{http.MethodGet, "/api/providers/p1/models?x=1", "", http.StatusBadRequest},
		{http.MethodGet, "/api/providers/missing/models", "", http.StatusNotFound},
		{http.MethodDelete, "/api/providers/p1/models", "", http.StatusMethodNotAllowed},
		{http.MethodPut, "/api/providers/p1/models", `{bad`, http.StatusBadRequest},
		{http.MethodPut, "/api/providers/p1/models", `{"models":{}}{}`, http.StatusBadRequest},
		{http.MethodPut, "/api/providers/p1/models", `{}`, http.StatusBadRequest},
		{http.MethodPut, "/api/providers/p1/models", `{"models":{" ":"m1"}}`, http.StatusBadRequest},
		{http.MethodPut, "/api/providers/p1/models", `{"models":{"m1":"m1"}}`, http.StatusBadGateway},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if rec.Code != tc.status {
			t.Errorf("%s %s: status=%d, want %d (body=%s)", tc.method, tc.path, rec.Code, tc.status, rec.Body.String())
		}
	}

	// Upstream 401 still returns 200 with discovery_error and configured static models so UI can render both.
	discRec := httptest.NewRecorder()
	g.ServeHTTP(discRec, httptest.NewRequest(http.MethodGet, "/api/providers/p1/models", http.NoBody))
	if discRec.Code != http.StatusOK || !strings.Contains(discRec.Body.String(), "upstream HTTP 401") || !strings.Contains(discRec.Body.String(), `"id":"m1"`) {
		t.Fatalf("discovery error payload = %d %s", discRec.Code, discRec.Body.String())
	}

	// formatPricing edge cases.
	if p, free := formatPricing("-1", "-1"); p != "Dynamic" || free {
		t.Fatalf("dynamic pricing = (%q, %v)", p, free)
	}
	if p, free := formatPricing("0.00000005", "0"); p != "$0.05 / $0 / 1M" || free {
		t.Fatalf("sub-cent pricing = (%q, %v)", p, free)
	}
}

func TestProviderChatStreamingAndBuffered(t *testing.T) {
	var seenStreamAuth, seenBufferedModel string
	streamUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenStreamAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req["stream"] != true {
			t.Fatalf("expected stream=true, got %v", req["stream"])
		}
		if req["model"] == "fail-429" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fw, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("ResponseWriter is not a Flusher")
		}
		_, _ = io.WriteString(w, ": comment\n\ndata: {\"choices\":[{\"delta\":{\"reasoning\":\"step 1\"}}]}\n\n")
		fw.Flush()
		time.Sleep(15 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello \"}}]}\n\n")
		fw.Flush()
		time.Sleep(15 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":20,\"total_tokens\":25}}\n\n")
		fw.Flush()
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer streamUpstream.Close()

	bufferedUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		seenBufferedModel, _ = req["model"].(string)
		if req["stream"] != false {
			t.Fatalf("expected stream=false, got %v", req["stream"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Buffered reply","reasoning":"plan"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":10,"total_tokens":14},"stats":{"tokens_per_second":88.5}}`)
	}))
	defer bufferedUpstream.Close()

	c := Config{
		Transport:        testTransportConfig(),
		Timeouts:         testTimeoutsConfig(),
		Limits:           testLimitsConfig(),
		UsageReplayLimit: new(100),
		Providers: []Provider{
			{Name: "openrouter", BaseURL: streamUpstream.URL, Auth: Auth{Type: "bearer", Token: "secret"}, Streaming: true, Models: map[string]string{"alias-m": "upstream-m"}},
			{Name: "buffered", BaseURL: bufferedUpstream.URL, Auth: Auth{Type: "none"}, Streaming: false, Models: map[string]string{"other": "other"}},
		},
	}
	g, err := newGateway(&c, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.transport.CloseIdleConnections)

	// Validation error cases.
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodGet, "/api/providers/openrouter/chat", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "/api/providers/openrouter/chat?x=1", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, http.StatusBadRequest},
		{http.MethodPost, "/api/providers/openrouter/chat", `{`, http.StatusBadRequest},
		{http.MethodPost, "/api/providers/openrouter/chat", `{"model":"","messages":[{"role":"user","content":"hi"}]}`, http.StatusBadRequest},
		{http.MethodPost, "/api/providers/openrouter/chat", `{"model":"m","messages":[]}`, http.StatusBadRequest},
		{http.MethodPost, "/api/providers/openrouter/chat", `{"model":"m","messages":[{"role":"tool","content":"hi"}]}`, http.StatusBadRequest},
		{http.MethodPost, "/api/providers/openrouter/chat", `{"model":"m","messages":[{"role":"user","content":" "}]}`, http.StatusBadRequest},
		{http.MethodPost, "/api/providers/openrouter/chat", `{"model":"fail-429","messages":[{"role":"user","content":"hi"}]}`, http.StatusTooManyRequests},
	} {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if rec.Code != tc.status {
			t.Errorf("%s %s: status=%d, want %d (%s)", tc.method, tc.path, rec.Code, tc.status, rec.Body.String())
		}
	}

	// Streaming un-enabled discovered model returns SSE events with terminal tok/s and usage.
	streamRec := httptest.NewRecorder()
	g.ServeHTTP(streamRec, httptest.NewRequest(http.MethodPost, "/api/providers/openrouter/chat", strings.NewReader(`{"model":"unenabled/model","messages":[{"role":"user","content":"Hi"}]}`)))
	if streamRec.Code != http.StatusOK || !strings.Contains(streamRec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream chat = %d %v %s", streamRec.Code, streamRec.Header(), streamRec.Body.String())
	}
	if seenStreamAuth != "Bearer secret" {
		t.Fatalf("auth header = %q", seenStreamAuth)
	}
	streamBody := streamRec.Body.String()
	if !strings.Contains(streamBody, `"delta":"Hello "`) || !strings.Contains(streamBody, `"content":"Hello world"`) || !strings.Contains(streamBody, `"reasoning":"step 1"`) || !strings.Contains(streamBody, `"tokens_per_second":`) {
		t.Fatalf("unexpected SSE body:\n%s", streamBody)
	}

	// Non-streaming buffered provider resolves JSON completion and preserves upstream stats.tokens_per_second.
	bufRec := httptest.NewRecorder()
	g.ServeHTTP(bufRec, httptest.NewRequest(http.MethodPost, "/api/providers/buffered/chat", strings.NewReader(`{"model":"local/test","messages":[{"role":"user","content":"Hi"}]}`)))
	if bufRec.Code != http.StatusOK {
		t.Fatalf("buffered chat = %d %s", bufRec.Code, bufRec.Body.String())
	}
	if seenBufferedModel != "local/test" {
		t.Fatalf("buffered model = %q", seenBufferedModel)
	}
	var bufOut providerChatResponse
	if err := json.Unmarshal(bufRec.Body.Bytes(), &bufOut); err != nil {
		t.Fatal(err)
	}
	if bufOut.Message.Content != "Buffered reply" || bufOut.Message.Reasoning != "plan" || bufOut.TokensPerSecond == nil || *bufOut.TokensPerSecond != 88.5 {
		t.Fatalf("buffered output = %+v", bufOut)
	}
}
