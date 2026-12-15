package main

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// seen is what a fake backend received.
type seen struct {
	method, path, query, body, creator, protocol, session string
}

func fakeBackend(t *testing.T, got chan<- seen) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, string(body), r.Header.Get("X-Creator"), r.Header.Get("MCP-Protocol-Version"), r.Header.Get("Mcp-Session-Id")}
		w.Header().Set("Mcp-Session-Id", "upstream-session")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newRequest builds a request to a test server.
func newRequest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// answer is what a test server sent back.
type answer struct {
	header http.Header
	body   string
	status int
}

// exchange sends req, reads the whole response, and closes it.
func exchange(t *testing.T, client *http.Client, req *http.Request) answer {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	err = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return answer{header: resp.Header, body: string(data), status: resp.StatusCode}
}

// get fetches target from a test server.
func get(t *testing.T, target string) answer {
	t.Helper()
	return exchange(t, http.DefaultClient, newRequest(t, http.MethodGet, target, ""))
}

func newTestUI(t *testing.T) (ui *httptest.Server, got chan seen) {
	t.Helper()
	got = make(chan seen, 1)
	b := fakeBackend(t, got)
	h, err := newHandler(&backends{chatTimeout: time.Minute, orchestrator: b.URL, agents: b.URL, policies: b.URL, blobs: b.URL, llm: b.URL, mcp: b.URL, tools: b.URL, evaluations: b.URL, connectors: b.URL, gitHost: b.URL}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ui = httptest.NewServer(h)
	t.Cleanup(ui.Close)
	return ui, got
}

func TestProxyRewritesPaths(t *testing.T) {
	ui, got := newTestUI(t)
	cases := []struct {
		method, path, want, body string
	}{
		{"GET", "/api/orchestrator/workflows", "/api/workflows", ""},
		{"POST", "/api/orchestrator/workflows/intake/versions", "/api/workflows/intake/versions", `{"name":"intake","steps":[]}`},
		{"POST", "/api/orchestrator/workflows/intake/runs", "/api/workflows/intake/runs", "document"},
		{"GET", "/api/orchestrator/runs/abc", "/api/runs/abc", ""},
		{"GET", "/api/orchestrator/artifacts/runs/abc/intake", "/api/artifacts/runs/abc/intake", ""},
		{"POST", "/api/orchestrator/decisions", "/api/decisions", `{"step":"confirm"}`},
		{"GET", "/api/agents/agents", "/agents", ""},
		{"GET", "/api/agents/agents/intake/v1", "/agents/intake/v1", ""},
		{"POST", "/api/agents/agents/intake", "/agents/intake", `{"files":{}}`},
		{"GET", "/api/policies/policies", "/policies", ""},
		{"GET", "/api/evaluations/runs", "/api/runs", ""},
		{"POST", "/api/evaluations/sets", "/api/sets", `{"name":"baseline","run_ids":["abc"]}`},
		{"GET", "/api/connectors/git/repositories", "/api/git/repositories", ""},
		{"PUT", "/api/connectors/git/repositories/claims-build", "/api/git/repositories/claims-build", `{"kind":"plain","url":"http://git-host:8080/claims-build.git"}`},
		{"DELETE", "/api/connectors/devpods/abc", "/api/devpods/abc", ""},
		{"POST", "/api/connectors/devpods/abc/publish-requests/1/decision", "/api/devpods/abc/publish-requests/1/decision", `{"decision":"approve"}`},
		{"POST", "/api/policies/policies/security", "/policies/security", `{"files":{}}`},
		{"GET", "/api/blobs/list/", "/list/", ""},
		{"GET", "/api/blobs/list/agents", "/list/agents", ""},
		{"GET", "/api/blobs/trace/abc", "/trace/abc", ""},
		{"GET", "/api/blobs/blobs/runs/abc/input", "/blobs/runs/abc/input", ""},
		{"GET", "/api/blobs/meta/runs/abc/input", "/meta/runs/abc/input", ""},
		{"GET", "/api/llm/v1/models", "/v1/models", ""},
		{"GET", "/api/llm/api/providers", "/api/providers", ""},
		{"GET", "/api/llm/api/providers/openrouter/models", "/api/providers/openrouter/models", ""},
		{"PUT", "/api/llm/api/providers/openrouter/models", "/api/providers/openrouter/models", `{"models":{"openrouter/free":"openrouter/free"}}`},
		{"POST", "/api/llm/api/providers/openrouter/chat", "/api/providers/openrouter/chat", `{"model":"openrouter/free","messages":[{"role":"user","content":"hi"}]}`},
		{"GET", "/api/mcp-gateway/api/services", "/api/services", ""},
		{"PUT", "/api/mcp-gateway/api/services/context7", "/api/services/context7", `{"allowlist":[]}`},
		{"GET", "/api/mcp-gateway/api/services/context7/tools", "/api/services/context7/tools", ""},
		{"POST", "/api/mcp-gateway/api/services/context7/test-connection", "/api/services/context7/test-connection", ""},
		{"POST", "/api/mcp-gateway/mcp/context7", "/mcp/context7", `{"jsonrpc":"2.0"}`},
		{"DELETE", "/api/mcp-gateway/mcp/context7", "/mcp/context7", ""},
		{"GET", "/api/tool-gateway/api/namespaces", "/api/namespaces", ""},
		{"POST", "/api/tool-gateway/mcp/factory", "/mcp/factory", `{"jsonrpc":"2.0"}`},
		{"GET", "/git/", "/", ""},
		{"GET", "/git/claims-review.git/info/refs", "/claims-review.git/info/refs", ""},
		{"POST", "/git/claims-review.git/git-receive-pack", "/claims-review.git/git-receive-pack", "pack data"},
	}
	for _, c := range cases {
		req := newRequest(t, c.method, ui.URL+c.path+"?x=1", c.body)
		req.Header.Set("X-Creator", "ada")
		req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		req.Header.Set("Mcp-Session-Id", "test-session")
		resp := exchange(t, http.DefaultClient, req)
		if resp.header.Get("Mcp-Session-Id") != "upstream-session" {
			t.Fatal("UI proxy dropped upstream session header")
		}
		if strings.HasPrefix(c.path, "/api/") && resp.header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s: Cache-Control = %q, want %q", c.method, c.path, resp.header.Get("Cache-Control"), "no-store")
		}
		if resp.status != http.StatusCreated {
			t.Fatalf("%s %s: status %d", c.method, c.path, resp.status)
		}
		s := <-got
		want := seen{c.method, c.want, "x=1", c.body, "ada", "2025-11-25", "test-session"}
		if s != want {
			t.Errorf("%s %s: backend got %+v, want %+v", c.method, c.path, s, want)
		}
	}
}

func TestLLMProxyOnlyListsModels(t *testing.T) {
	ui, got := newTestUI(t)
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/llm/v1/chat/completions"},
		{"POST", "/api/llm/v1/models"},
		{"GET", "/api/llm/v1/models/some-model"},
	} {
		resp := exchange(t, http.DefaultClient, newRequest(t, c.method, ui.URL+c.path, `{"model":"some-model"}`))
		if resp.status < 400 {
			t.Errorf("%s %s: status %d, want an error", c.method, c.path, resp.status)
		}
	}
	select {
	case s := <-got:
		t.Errorf("gateway reached: %+v", s)
	default:
	}
}

func TestBlobsProxyIsReadOnly(t *testing.T) {
	ui, got := newTestUI(t)
	for _, method := range []string{"PUT", "DELETE", "POST"} {
		resp := exchange(t, http.DefaultClient, newRequest(t, method, ui.URL+"/api/blobs/blobs/x", "data"))
		if resp.status != http.StatusMethodNotAllowed {
			t.Errorf("%s: status %d, want 405", method, resp.status)
		}
	}
	select {
	case s := <-got:
		t.Errorf("backend reached: %+v", s)
	default:
	}
}

func TestBlobsProxyAllowsBatchRead(t *testing.T) {
	ui, got := newTestUI(t)
	body := `{"ids":["runs/a/metadata.json"]}`
	req := newRequest(t, http.MethodPost, ui.URL+"/api/blobs/blobs/batch", body)
	req.Header.Set("Content-Type", "application/json")
	resp := exchange(t, http.DefaultClient, req)
	if resp.status != http.StatusCreated {
		t.Fatalf("POST /api/blobs/blobs/batch: status %d, want 201", resp.status)
	}
	if s := <-got; s.method != http.MethodPost || s.path != "/blobs/batch" || s.body != body {
		t.Fatalf("backend got %+v", s)
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/blobs/blobs/batch/extra"},
		{http.MethodPost, "/api/blobs/blobs/x"},
		{http.MethodPost, "/api/blobs/batch"},
		{http.MethodPut, "/api/blobs/blobs/batch"},
		{http.MethodDelete, "/api/blobs/blobs/batch"},
	} {
		refused := exchange(t, http.DefaultClient, newRequest(t, c.method, ui.URL+c.path, body))
		if refused.status != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: status %d, want 405", c.method, c.path, refused.status)
		}
	}
	select {
	case s := <-got:
		t.Errorf("backend reached for disallowed batch request: %+v", s)
	default:
	}
}

func TestBackendDownReturnsJSONError(t *testing.T) {
	h, err := newHandler(&backends{chatTimeout: time.Minute, orchestrator: "http://127.0.0.1:1", agents: "http://127.0.0.1:1", policies: "http://127.0.0.1:1", blobs: "http://127.0.0.1:1"}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/orchestrator/workflows", http.NoBody))
	var body map[string]string
	if rec.Code != http.StatusBadGateway || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["error"] == "" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestServesIndexAndHealth(t *testing.T) {
	ui, _ := newTestUI(t)
	for path, want := range map[string]string{"/": "Software Factory", "/healthz": `"status":"ok"`, "/app.js": "function api("} {
		resp := get(t, ui.URL+path)
		if resp.status != http.StatusOK || !strings.Contains(resp.body, want) {
			t.Errorf("GET %s: %d, body lacks %q", path, resp.status, want)
		}
	}
}

func TestBlobsProxyAllowsTaskUploads(t *testing.T) {
	ui, got := newTestUI(t)
	template := exchange(t, http.DefaultClient, newRequest(t, http.MethodPut, ui.URL+"/api/blobs/blobs/templates/tasks/t.md", "tpl"))
	if template.status == http.StatusMethodNotAllowed {
		t.Fatal("template upload rejected")
	}
	<-got
	req := newRequest(t, http.MethodPut, ui.URL+"/api/blobs/blobs/tasks/demo/example.md", "task")
	req.Header.Set("X-Creator", "ada")
	task := exchange(t, http.DefaultClient, req)
	if task.status == http.StatusMethodNotAllowed {
		t.Fatal("task upload rejected")
	}
	s := <-got
	if s.method != http.MethodPut || s.path != "/blobs/tasks/demo/example.md" || s.body != "task" || s.creator != "ada" {
		t.Fatalf("backend got %+v", s)
	}
	// A task outside a collection is refused before it reaches the backend.
	flat := exchange(t, http.DefaultClient, newRequest(t, http.MethodPut, ui.URL+"/api/blobs/blobs/tasks/loose.md", "x"))
	if flat.status != http.StatusBadRequest {
		t.Fatalf("flat task upload: %d, want 400", flat.status)
	}
	deleted := exchange(t, http.DefaultClient, newRequest(t, http.MethodDelete, ui.URL+"/api/blobs/blobs/tasks/demo/example.md", ""))
	if deleted.status == http.StatusMethodNotAllowed {
		t.Fatal("task delete rejected")
	}
	if s = <-got; s.method != http.MethodDelete || s.path != "/blobs/tasks/demo/example.md" {
		t.Fatalf("backend got %+v", s)
	}
	for _, path := range []string{"/api/blobs/blobs/tasks/", "/api/blobs/blobs/other/x"} {
		refused := exchange(t, http.DefaultClient, newRequest(t, http.MethodPut, ui.URL+path, "x"))
		if refused.status != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d", path, refused.status)
		}
	}
}

func TestChatProxyForwardsOnlyThroughTheOrchestrator(t *testing.T) {
	ui, got := newTestUI(t)
	body := `{"trace_id":"abc","step_id":"talk","session":"user-sessions/abc/talk","tab":"triage","agent":"triage@v1","message":"hello","created_by":"ada"}`
	chat := newRequest(t, http.MethodPost, ui.URL+"/api/agent/chat", body)
	chat.Header.Set("Content-Type", "application/json")
	accepted := exchange(t, http.DefaultClient, chat)
	if accepted.status != http.StatusCreated {
		t.Fatalf("chat: status %d", accepted.status)
	}
	if s := <-got; s.method != http.MethodPost || s.path != "/api/sessions/chat" || s.body != body {
		t.Fatalf("orchestrator got %+v", s)
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/agent/chat"},
		{"PUT", "/api/agent/chat"},
		{"DELETE", "/api/agent/chat"},
		{"POST", "/api/agent/chat/extra"},
		{"POST", "/api/agent/healthz"},
		{"GET", "/api/agent/healthz"},
		{"POST", "/api/agent/"},
	} {
		resp := exchange(t, http.DefaultClient, newRequest(t, c.method, ui.URL+c.path, body))
		if resp.status < 400 {
			t.Errorf("%s %s: status %d, want an error", c.method, c.path, resp.status)
		}
	}
	select {
	case s := <-got:
		t.Errorf("agent reached: %+v", s)
	default:
	}
}

// A chat turn may take minutes: the proxy waits for a slow answer and gives up only at its deadline.
func TestAgentChatProxyWaitsUntilItsDeadline(t *testing.T) {
	release := make(chan struct{})
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"reply":"done"}`))
	}))
	t.Cleanup(agent.Close)
	chat := func(timeout time.Duration) answer {
		h, err := newHandler(&backends{chatTimeout: timeout, orchestrator: agent.URL, agents: agent.URL, policies: agent.URL, blobs: agent.URL}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		ui := httptest.NewServer(h)
		defer ui.Close()
		req := newRequest(t, http.MethodPost, ui.URL+"/api/agent/chat", `{}`)
		req.Header.Set("Content-Type", "application/json")
		return exchange(t, http.DefaultClient, req)
	}

	late := chat(50 * time.Millisecond)
	var failure map[string]string
	err := json.Unmarshal([]byte(late.body), &failure)
	if err != nil {
		t.Fatalf("past the deadline: body %q: %v", late.body, err)
	}
	if late.status != http.StatusBadGateway || failure["error"] == "" {
		t.Fatalf("past the deadline: status %d %v, want 502 with an error", late.status, failure)
	}

	go func() { time.Sleep(300 * time.Millisecond); close(release) }()
	slow := chat(time.Minute)
	if slow.status != http.StatusOK || slow.body != `{"reply":"done"}` {
		t.Fatalf("slow answer: status %d %q", slow.status, slow.body)
	}
}

func TestBlobsProxyAllowsSessionFiles(t *testing.T) {
	ui, got := newTestUI(t)
	long := strings.Repeat("a", 100)
	for _, c := range []struct {
		method, path string
		allowed      bool
	}{
		{"PUT", "user-sessions/abc/talk/files/notes.md", true},
		{"DELETE", "user-sessions/abc/talk/files/notes.md", true},
		{"PUT", "user-sessions/abc/talk/files/data.json", true},
		{"PUT", "user-sessions/abc/talk/files/plain.txt", true},
		{"PUT", "user-sessions/abc/route/talk/files/input-intake.md", true}, // a routed child
		{"PUT", "user-sessions/abc/talk/files/" + long + ".md", true},
		{"PUT", "user-sessions/abc/talk/files/" + long + "a.md", false}, // name too long
		{"POST", "user-sessions/abc/talk/files/notes.md", false},
		{"PUT", "user-sessions/abc/talk/chats/main.json", false},
		{"DELETE", "user-sessions/abc/talk/chats/main.json", false},
		{"PUT", "user-sessions/abc/talk/completed.json", false},
		{"DELETE", "user-sessions/abc/talk/completed.json", false},
		{"PUT", "user-sessions/abc/talk/files/picture.png", false},
		{"PUT", "user-sessions/abc/talk/files/config.yaml", false},
		{"PUT", "user-sessions/abc/talk/files/.hidden.md", false},
		{"PUT", "user-sessions/abc/talk/files/sub/notes.md", false},
		{"PUT", "user-sessions/abc/talk/files/notes.md.exe", false},
		{"PUT", "user-sessions/abc/talk/files/", false},
		{"PUT", "user-sessions/abc/files/notes.md", false}, // no step
		{"PUT", "user-sessions/files/notes.md", false},
		{"PUT", "runs/abc/talk/files/notes.md", false},
		{"DELETE", "runs/abc/user-sessions/abc/talk/files/notes.md", false},
	} {
		req := newRequest(t, c.method, ui.URL+"/api/blobs/blobs/"+c.path, "text")
		req.Header.Set("X-Creator", "ada")
		resp := exchange(t, http.DefaultClient, req)
		if !c.allowed {
			if resp.status != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: status %d, want 405", c.method, c.path, resp.status)
			}
			select {
			case s := <-got:
				t.Errorf("%s %s reached the blobstore: %+v", c.method, c.path, s)
			default:
			}
			continue
		}
		if resp.status != http.StatusCreated {
			t.Errorf("%s %s: status %d", c.method, c.path, resp.status)
			continue
		}
		if s := <-got; s.method != c.method || s.path != "/blobs/"+c.path || s.creator != "ada" {
			t.Errorf("%s %s: blobstore got %+v", c.method, c.path, s)
		}
	}
}

// Coverage: encoded and malformed session paths never reach the blobstore as a write.
func TestBlobsProxyRejectsDisguisedSessionPaths(t *testing.T) {
	ui, got := newTestUI(t)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, path := range []string{
		"user-sessions/abc/talk/files/notes.md/extra",
		"user-sessions/abc/talk/files/notes.md/",
		"user-sessions/abc/talk/files/notes.md%0A",
		"user-sessions/abc/talk/files/notes.md%00",
		"user-sessions/abc/talk/files/sub%2Fnotes.md",
		"user-sessions/abc/talk/files/%2e%2e/completed.json",
		"user-sessions/abc/talk/files/..%2Fchats%2Fmain.json",
		"user-sessions/abc/talk/files/../chats/main.json",
		"user-sessions/abc/talk//files/notes.md",
		"user-sessions/abc/%2e%2e/files/notes.md",
		"user-sessions/abc/.hidden/files/notes.md",
		"User-Sessions/abc/talk/files/notes.md",
		"user-sessions/abc/talk/Files/notes.md",
		"user-sessions/abc/talk/files/notes.MD",
		"user-sessions/abc/talk/chats%2Ffiles/../main.json",
	} {
		for _, method := range []string{"PUT", "DELETE"} {
			resp := exchange(t, client, newRequest(t, method, ui.URL+"/api/blobs/blobs/"+path, "text"))
			if resp.status < 300 {
				t.Errorf("%s %s: status %d, want a refusal", method, path, resp.status)
			}
			select {
			case s := <-got:
				t.Errorf("%s %s reached the blobstore: %+v", method, path, s)
			default:
			}
		}
	}
}

// The vendored Mermaid file is served from the UI itself, with nothing that would stop it
// from running, and may be cached only when the request names its version.
func TestServesVendoredMermaid(t *testing.T) {
	ui, _ := newTestUI(t)
	for query, want := range map[string]string{"": "no-store", "?v=1": "public, max-age=31536000, immutable"} {
		resp := get(t, ui.URL+"/vendor/mermaid.min.js"+query)
		if resp.status != http.StatusOK || !strings.Contains(resp.body, "mermaid") {
			t.Fatalf("GET /vendor/mermaid.min.js%s: status %d, %d bytes", query, resp.status, len(resp.body))
		}
		if got := resp.header.Get("Cache-Control"); got != want {
			t.Errorf("Cache-Control%s = %q, want %q", query, got, want)
		}
		if !strings.Contains(resp.header.Get("Content-Type"), "javascript") {
			t.Errorf("Content-Type = %q", resp.header.Get("Content-Type"))
		}
		if csp := resp.header.Get("Content-Security-Policy"); csp != "" {
			t.Errorf("unexpected Content-Security-Policy %q", csp)
		}
	}
	resp := get(t, ui.URL+"/app.js?v=1")
	if got := resp.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("app.js Cache-Control = %q, want no-store", got)
	}
}

type failingCloser struct{ err error }

func (f failingCloser) Close() error { return f.err }

func TestEnvAndCloseAfter(t *testing.T) {
	t.Setenv("FACTORY_UI_TEST_ENV", "")
	if _, err := requiredEnv("FACTORY_UI_TEST_ENV"); err == nil {
		t.Fatal("expected error for unset requiredEnv")
	}
	t.Setenv("FACTORY_UI_TEST_ENV", "custom")
	var bound string
	if err := loadRequiredEnv([]envBinding{{&bound, "FACTORY_UI_TEST_ENV"}}); err != nil || bound != "custom" {
		t.Fatalf("loadRequiredEnv = (%q, %v), want (custom, nil)", bound, err)
	}
	if err := loadRequiredEnv([]envBinding{{&bound, "FACTORY_UI_TEST_MISSING"}}); err == nil {
		t.Fatal("expected error for missing envBinding")
	}

	baseErr := errors.New("base")
	closeErr := errors.New("close")
	joined := closeAfter(baseErr, failingCloser{err: closeErr})
	if !errors.Is(joined, baseErr) || !errors.Is(joined, closeErr) {
		t.Fatalf("closeAfter = %v", joined)
	}
}

func TestNewHandlerValidationAndOptionalRoutes(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	base := func() *backends {
		return &backends{chatTimeout: time.Minute, orchestrator: "http://x", agents: "http://x", policies: "http://x", blobs: "http://x"}
	}
	const badURL = "not-a-url"
	badCases := []struct {
		apply func(*backends)
		name  string
	}{
		{func(b *backends) { b.orchestrator = badURL }, "orchestrator"},
		{func(b *backends) { b.evaluations = badURL }, "evaluations"},
		{func(b *backends) { b.skills = badURL }, "skills"},
		{func(b *backends) { b.connectors = badURL }, "connectors"},
		{func(b *backends) { b.gitHost = badURL }, "gitHost"},
		{func(b *backends) { b.mcp = badURL }, "mcp"},
		{func(b *backends) { b.llm = badURL }, "llm"},
	}
	for _, tc := range badCases {
		b := base()
		tc.apply(b)
		if _, err := newHandler(b, logger); err == nil {
			t.Errorf("%s: expected error for invalid backend URL", tc.name)
		}
	}

	got := make(chan seen, 1)
	backend := fakeBackend(t, got)
	b := base()
	b.skills = backend.URL
	b.observability = &observabilityClient{http: http.DefaultClient}
	h, err := newHandler(b, logger)
	if err != nil {
		t.Fatal(err)
	}
	ui := httptest.NewServer(h)
	t.Cleanup(ui.Close)

	resp := get(t, ui.URL+"/api/skills/skills/demo")
	if resp.status != http.StatusCreated {
		t.Fatalf("skills status = %d", resp.status)
	}
	if s := <-got; s.path != "/skills/demo" {
		t.Fatalf("skills path = %q", s.path)
	}
	obs := get(t, ui.URL+"/api/observability/health")
	if obs.status != http.StatusOK {
		t.Fatalf("observability health = %d", obs.status)
	}
}
