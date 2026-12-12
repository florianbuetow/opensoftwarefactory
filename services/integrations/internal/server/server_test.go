package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/config"
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/oauth"
	"opensoftwarefactory/integrations/internal/providers"
	"opensoftwarefactory/integrations/internal/transport"
)

type memBlobs struct {
	objects map[string]struct {
		rev  string
		data []byte
	}
	mu  sync.Mutex
	seq int
}

func newMemBlobs() *memBlobs {
	return &memBlobs{objects: map[string]struct {
		rev  string
		data []byte
	}{}}
}

func (m *memBlobs) GetWithRevision(_ context.Context, id string) (data []byte, rev string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.objects[id]
	if !ok {
		return nil, "", domain.ErrNotFound
	}
	return append([]byte(nil), v.data...), v.rev, nil
}

func (m *memBlobs) PutIfAbsent(_ context.Context, id string, data []byte, _ string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objects[id]; ok {
		return "", domain.ErrPreconditionFailed
	}
	m.seq++
	rev := "r" + string(rune('0'+m.seq))
	m.objects[id] = struct {
		rev  string
		data []byte
	}{rev: rev, data: append([]byte(nil), data...)}
	return rev, nil
}

func (m *memBlobs) PutIfMatch(_ context.Context, id string, data []byte, _, revision string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.objects[id]
	if !ok || cur.rev != revision {
		return "", domain.ErrPreconditionFailed
	}
	m.seq++
	rev := "r" + string(rune('0'+m.seq))
	m.objects[id] = struct {
		rev  string
		data []byte
	}{rev: rev, data: append([]byte(nil), data...)}
	return rev, nil
}

func (m *memBlobs) PutJSON(_ context.Context, id string, value any, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.seq++
	rev := "r" + string(rune('0'+m.seq))
	m.objects[id] = struct {
		rev  string
		data []byte
	}{rev: rev, data: data}
	return nil
}

func (m *memBlobs) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

func (m *memBlobs) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objects[id]; !ok {
		return domain.ErrNotFound
	}
	delete(m.objects, id)
	return nil
}

type memSecrets struct {
	data map[string]map[string]string
	mu   sync.Mutex
}

func newMemSecrets() *memSecrets { return &memSecrets{data: map[string]map[string]string{}} }
func (s *memSecrets) ApplySecret(_ context.Context, name string, _, data map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[name] = maps.Clone(data)
	return nil
}

func (s *memSecrets) Secret(_ context.Context, name string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[name]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return maps.Clone(v), nil
}

func (s *memSecrets) DeleteSecret(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data[name]; !ok {
		return domain.ErrNotFound
	}
	delete(s.data, name)
	return nil
}

type fakePub struct {
	err    error
	events []*domain.NormalizedEvent
	mu     sync.Mutex
}

func (p *fakePub) Publish(_ context.Context, ev *domain.NormalizedEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.events = append(p.events, ev)
	return nil
}

type fakeNativePoller struct {
	tools      *domain.ToolSet
	probeErr   error
	pollEvents []*domain.NormalizedEvent
}

func (f *fakeNativePoller) Kind() string { return "telegram" }
func (f *fakeNativePoller) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{Kind: "telegram", DisplayName: "Telegram", Mode: "native", EventTypes: []string{"message"}}
}

func (f *fakeNativePoller) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	if strings.TrimSpace(auth["bot_token"]) == "" {
		return nil, errors.New("bot_token is required")
	}
	return raw, nil
}

func (f *fakeNativePoller) TestConnection(_ context.Context, _ json.RawMessage, _ domain.AuthMaterial) (domain.ProbeResult, error) {
	if f.probeErr != nil {
		return domain.ProbeResult{}, f.probeErr
	}
	return domain.ProbeResult{OK: true, Identity: "@bot"}, nil
}
func (f *fakeNativePoller) Tools() []domain.ToolSpec { return f.tools.Tools() }
func (f *fakeNativePoller) CallTool(ctx context.Context, cfg json.RawMessage, auth domain.AuthProvider, tool string, args json.RawMessage) (string, error) {
	return f.tools.Call(ctx, cfg, auth, tool, args)
}

func (f *fakeNativePoller) Poll(_ context.Context, _ *domain.Instance, _ domain.AuthProvider, c *domain.SyncCursor) ([]*domain.NormalizedEvent, *domain.SyncCursor, error) {
	c.LastID = "poll-1"
	return f.pollEvents, c, nil
}

func (f *fakeNativePoller) ParseWebhook(_ context.Context, inst *domain.Instance, _ domain.AuthMaterial, _ map[string]string, body []byte) ([]*domain.NormalizedEvent, error) {
	if string(body) == "bad" {
		return nil, errors.New("bad signature")
	}
	return []*domain.NormalizedEvent{{EventID: "ev-wh-1", Kind: inst.Kind, InstanceID: inst.ID, EventType: "message"}}, nil
}

type fakeProxyStreamer struct {
	upstreamURL string
	kind        string
	streamCalls int
}

func (f *fakeProxyStreamer) Kind() string {
	if f.kind != "" {
		return f.kind
	}
	return "slack"
}

func (f *fakeProxyStreamer) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{Kind: "slack", DisplayName: "Slack", Mode: "proxy", EventTypes: []string{"mention"}}
}

func (f *fakeProxyStreamer) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	if strings.TrimSpace(auth["bot_token"]) == "" {
		return nil, errors.New("bot_token required")
	}
	return raw, nil
}

func (f *fakeProxyStreamer) TestConnection(context.Context, json.RawMessage, domain.AuthMaterial) (domain.ProbeResult, error) {
	return domain.ProbeResult{OK: true, Identity: "slack-bot"}, nil
}

func (f *fakeProxyStreamer) MCPTarget(_ context.Context, _ json.RawMessage, auth domain.AuthProvider) (domain.MCPUpstream, error) {
	mat, err := auth.Material(context.Background())
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	return domain.MCPUpstream{
		URL:     f.upstreamURL,
		Headers: map[string]string{"Authorization": "Bearer " + mat["bot_token"]},
		Secrets: mat.Secrets(),
	}, nil
}

func (f *fakeProxyStreamer) RunStream(ctx context.Context, inst *domain.Instance, _ domain.AuthProvider, emit func(context.Context, *domain.NormalizedEvent) error) error {
	f.streamCalls++
	_ = emit(ctx, &domain.NormalizedEvent{EventID: "ev-stream-1", Kind: inst.Kind, InstanceID: inst.ID, EventType: "mention"})
	<-ctx.Done()
	return nil
}

func TestServerCRUDToolsWebhookAndPoll(t *testing.T) {
	t.Parallel()
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}`)
		case "tools/list":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"discover"},{"name":"executeRead"},{"name":"slack_send","description":"send","inputSchema":{"type":"object"}}]}}`)
		case "tools/call":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"proxied-ok"}]}}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(upstreamSrv.Close)

	blobs := newMemBlobs()
	secrets := newMemSecrets()
	pub := &fakePub{}
	reg := providers.NewRegistry()
	prov := &fakeNativePoller{
		tools: domain.NewToolSet(domain.ToolSpecHandler{
			Spec: domain.ToolSpec{Name: "send_msg", Description: "send", InputSchema: json.RawMessage(`{"type":"object"}`)},
			Handler: func(_ context.Context, _ json.RawMessage, _ domain.AuthProvider, args json.RawMessage) (string, error) {
				return "sent:" + string(args), nil
			},
		}),
		pollEvents: []*domain.NormalizedEvent{{EventID: "ev-p-1", Kind: "telegram", InstanceID: "tg-1", EventType: "message"}},
	}
	streamer := &fakeProxyStreamer{upstreamURL: upstreamSrv.URL}
	jira := &fakeProxyStreamer{upstreamURL: upstreamSrv.URL, kind: "jira"}
	reg.Register(prov)
	reg.Register(streamer)
	reg.Register(jira)

	cfg := &config.Config{MaxBodyBytes: 1 << 20, MaxMCPBodyBytes: 1 << 20, MaxWebhookBodyBytes: 1 << 20, SyncLookback: 10 * time.Minute, DefaultPollInterval: time.Minute, ReconnectBase: 5 * time.Millisecond, ReconnectMax: 10 * time.Millisecond}
	oauthMgr := oauth.NewManager(secrets, SecretName, time.Minute)
	srv := New(cfg, reg, blobs, secrets, oauthMgr, pub, transport.NewClient(upstreamSrv.Client(), 5*time.Second, 1<<20), slog.New(slog.DiscardHandler))
	h := srv.Handler()

	// healthz, readyz, providers
	if rec := req(h, http.MethodGet, "/healthz", ""); rec.Code != 200 {
		t.Fatalf("healthz=%d", rec.Code)
	}
	if rec := req(h, http.MethodGet, "/readyz", ""); rec.Code != 503 {
		t.Fatalf("readyz before ready=%d", rec.Code)
	}
	srv.SetReady(true)
	if rec := req(h, http.MethodGet, "/readyz", ""); rec.Code != 200 {
		t.Fatalf("readyz after ready=%d", rec.Code)
	}
	if rec := req(h, http.MethodGet, "/api/providers", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "slack") {
		t.Fatalf("providers=%d %s", rec.Code, rec.Body.String())
	}

	// Create instance
	rec := req(h, http.MethodPost, "/api/instances", `{"id":"tg-1","kind":"telegram","name":"Ops Bot","config":{},"secrets":{"bot_token":"sec-123"}}`)
	if rec.Code != 201 {
		t.Fatalf("create=%d %s", rec.Code, rec.Body.String())
	}
	var created domain.Instance
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.Revision == "" {
		t.Fatal("missing revision")
	}

	// Secret never exposed in GET /api/instances
	listRec := req(h, http.MethodGet, "/api/instances?kind=telegram", "")
	if listRec.Code != 200 || strings.Contains(listRec.Body.String(), "sec-123") {
		t.Fatalf("list=%d body=%s", listRec.Code, listRec.Body.String())
	}

	// Update preserving existing secret when omitted, failing on stale revision.
	if rec = req(h, http.MethodPut, "/api/instances/tg-1", `{"kind":"telegram","name":"Ops 2","config":{}}`); rec.Code != 412 {
		t.Fatalf("stale put=%d", rec.Code)
	}
	rec = req(h, http.MethodPut, "/api/instances/tg-1", `{"kind":"telegram","name":"Ops 2","revision":"`+created.Revision+`","config":{}}`)
	if rec.Code != 200 {
		t.Fatalf("put=%d %s", rec.Code, rec.Body.String())
	}

	// Test, tools, tool call, MCP, sync, webhook (plus 5xx webhook publish error!)
	if rec = req(h, http.MethodPost, "/api/instances/tg-1/test", ""); rec.Code != 200 {
		t.Fatalf("test=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodGet, "/api/instances/tg-1/tools", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "send_msg") {
		t.Fatalf("tools=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances/tg-1/tools/call", `{"name":"send_msg","arguments":{"text":"hi"}}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), "sent:") {
		t.Fatalf("callTool=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances/tg-1/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), "send_msg") {
		t.Fatalf("mcp=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances/tg-1/sync", ""); rec.Code != 200 || len(pub.events) != 1 {
		t.Fatalf("sync=%d events=%d %s", rec.Code, len(pub.events), rec.Body.String())
	}
	pub.err = errors.New("jetstream down")
	if rec = req(h, http.MethodPost, "/api/instances/tg-1/webhook", `ok`); rec.Code != 502 {
		t.Fatalf("expected 502 on webhook publish failure, got %d %s", rec.Code, rec.Body.String())
	}
	pub.err = nil
	if rec = req(h, http.MethodPost, "/api/instances/tg-1/webhook", `ok`); rec.Code != 202 || len(pub.events) != 2 {
		t.Fatalf("webhook=%d events=%d %s", rec.Code, len(pub.events), rec.Body.String())
	}
	if rec = req(h, http.MethodDelete, "/api/instances/tg-1", ""); rec.Code != 204 {
		t.Fatalf("delete=%d %s", rec.Code, rec.Body.String())
	}

	// Proxy instance CRUD + tools/call + /mcp proxy + background stream reconcile/run + error paths.
	if rec = req(h, http.MethodPost, "/api/instances", `{"id":"sl-1","kind":"slack","name":"Eng Slack","config":{},"secrets":{"bot_token":"xoxb-sec"}}`); rec.Code != 201 {
		t.Fatalf("create slack=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodGet, "/api/instances/sl-1", ""); rec.Code != 200 {
		t.Fatalf("get sl-1=%d", rec.Code)
	}
	if rec = req(h, http.MethodGet, "/api/instances/sl-1/tools", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "slack_send") {
		t.Fatalf("slack tools=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances/sl-1/tools/call", `{"name":"slack_send","arguments":{"text":"yo"}}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), "proxied-ok") {
		t.Fatalf("slack call=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances/sl-1/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), "slack_send") {
		t.Fatalf("slack mcp=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances", `{"id":"ji-1","kind":"jira","name":"Jira","config":{},"secrets":{"bot_token":"jira-secret"}}`); rec.Code != 201 {
		t.Fatalf("create jira=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodGet, "/api/instances/ji-1/tools", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "slack_send") || strings.Contains(rec.Body.String(), "discover") || strings.Contains(rec.Body.String(), "executeRead") {
		t.Fatalf("jira tools=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances/ji-1/tools/call", `{"name":"discover","arguments":{}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("jira direct dispatcher=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances/ji-1/mcp", `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"executeWrite","arguments":{}}}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code":-32601`) {
		t.Fatalf("jira raw dispatcher=%d %s", rec.Code, rec.Body.String())
	}
	if rec = req(h, http.MethodPost, "/api/instances/sl-1/sync", ""); rec.Code != 409 {
		t.Fatalf("sync non-poller expected 409, got %d", rec.Code)
	}
	if rec = req(h, http.MethodPost, "/api/instances/sl-1/webhook", `{}`); rec.Code != 501 {
		t.Fatalf("webhook non-parser expected 501, got %d", rec.Code)
	}
	if rec = req(h, http.MethodPost, "/api/instances/missing", "{}"); rec.Code != 405 && rec.Code != 404 {
		t.Fatalf("post /id=%d", rec.Code)
	}

	// Trigger poller + streamer via Run loop briefly.
	if rec = req(h, http.MethodPost, "/api/instances", `{"id":"tg-2","kind":"telegram","name":"TG Poll","config":{},"secrets":{"bot_token":"tg-sec"}}`); rec.Code != 201 {
		t.Fatalf("create tg-2=%d", rec.Code)
	}
	runCtx, cancelRun := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Run(runCtx)
	}()
	time.Sleep(40 * time.Millisecond)
	cancelRun()
	<-done
	if streamer.streamCalls == 0 {
		t.Fatal("expected streamer RunStream invoked by ReconcileOnce/Run")
	}

	// Validation & error branches: disabled instance, failing test probe, invalid id, unknown provider, tool call errors.
	if rec = req(h, http.MethodPost, "/api/instances", `{"id":"BAD_ID"}`); rec.Code != 422 {
		t.Fatalf("bad id=%d", rec.Code)
	}
	if rec = req(h, http.MethodPost, "/api/instances", `{"id":"u1","kind":"unknown","name":"U","config":{}}`); rec.Code != 422 {
		t.Fatalf("unknown kind=%d", rec.Code)
	}
	if rec = req(h, http.MethodGet, "/api/instances/missing", ""); rec.Code != 404 {
		t.Fatalf("missing instance=%d", rec.Code)
	}
	prov.probeErr = errors.New("boom tg-sec")
	if rec = req(h, http.MethodPost, "/api/instances/tg-2/test", ""); rec.Code != 502 || strings.Contains(rec.Body.String(), "tg-sec") {
		t.Fatalf("probe err=%d %s", rec.Code, rec.Body.String())
	}
	prov.probeErr = nil
	if rec = req(h, http.MethodPost, "/api/instances/tg-2/tools/call", `{"name":"unknown","arguments":{}}`); rec.Code != 502 {
		t.Fatalf("unknown tool=%d", rec.Code)
	}
	if rec = req(h, http.MethodPost, "/api/instances/tg-2/webhook", `bad`); rec.Code != 401 {
		t.Fatalf("bad webhook=%d", rec.Code)
	}

	// Disabled instance blocks MCP, callTool, sync, webhook.
	var tg2 domain.Instance
	_ = json.Unmarshal(req(h, http.MethodGet, "/api/instances/tg-2", "").Body.Bytes(), &tg2)
	if rec = req(h, http.MethodPut, "/api/instances/tg-2", `{"kind":"telegram","name":"TG Poll","revision":"`+tg2.Revision+`","enabled":false,"intake_enabled":false,"config":{"poll_timeout_seconds":2}}`); rec.Code != 200 {
		t.Fatalf("disable tg-2=%d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/tools/call", "/mcp", "/sync", "/webhook"} {
		body := `{}`
		if path == "/tools/call" {
			body = `{"name":"send_msg","arguments":{}}`
		}
		if r2 := req(h, http.MethodPost, "/api/instances/tg-2"+path, body); r2.Code != 409 {
			t.Fatalf("disabled %s expected 409, got %d (%s)", path, r2.Code, r2.Body.String())
		}
	}
	// Kind immutability & put-create path & invalid requests.
	if r2 := req(h, http.MethodPut, "/api/instances/tg-2", `{"kind":"slack","name":"X","revision":"r","config":{}}`); r2.Code != 412 && r2.Code != 422 {
		t.Fatalf("kind mismatch=%d", r2.Code)
	}
	if r2 := req(h, http.MethodPut, "/api/instances/tg-new", `{"kind":"telegram","name":"TG New","config":{},"secrets":{"bot_token":"t"}}`); r2.Code != 201 {
		t.Fatalf("put-create=%d %s", r2.Code, r2.Body.String())
	}
	if r2 := req(h, http.MethodPost, "/api/instances", `{bad`); r2.Code != 400 {
		t.Fatalf("bad json=%d", r2.Code)
	}
	if r2 := req(h, http.MethodDelete, "/api/instances/BAD_ID", ""); r2.Code != 422 {
		t.Fatalf("delete bad id=%d", r2.Code)
	}

	// Cursor load/save, poll error path, instancePollInterval parsing, and stream backoff recovery.
	_ = blobs.PutJSON(t.Context(), cursorObject("tg-2"), domain.SyncCursor{LastID: "prev-1"}, creatorName)
	loadedCur, curRev, err := srv.loadCursor(t.Context(), &domain.Instance{ID: "tg-2"})
	if err != nil || loadedCur.LastID != "prev-1" || curRev == "" {
		t.Fatalf("loadCursor=%+v rev=%q err=%v", loadedCur, curRev, err)
	}
	if err := srv.saveCursor(t.Context(), "tg-2", loadedCur, curRev); err != nil {
		t.Fatalf("saveCursor=%v", err)
	}
	if d := srv.instancePollInterval(&domain.Instance{Config: json.RawMessage(`{"poll_interval_seconds":12}`)}); d != 12*time.Second {
		t.Fatalf("poll interval float=%v", d)
	}
	if d := srv.instancePollInterval(&domain.Instance{Config: json.RawMessage(`{"poll_interval_seconds":"15"}`)}); d != 15*time.Second {
		t.Fatalf("poll interval str=%v", d)
	}
	srv.recordSyncError(t.Context(), "tg-2", errors.New("sync hiccup"))
	if got := srv.instancePollInterval(&domain.Instance{Config: json.RawMessage(`{}`)}); got != cfg.DefaultPollInterval {
		t.Fatalf("default poll interval=%v", got)
	}
	if _, _, err := srv.loadCursor(t.Context(), &domain.Instance{ID: "missing-cur"}); err != nil {
		t.Fatalf("fresh lookback cursor=%v", err)
	}
	// Streamer reconnect backoff & delete cleanup + empty listAll + stopStream coverage.
	srv.stopStream("non-existent")
	streamErrCtx, cancelStreamErr := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancelStreamErr()
	srv.runStreamLoop(streamErrCtx, &domain.Instance{ID: "failing-stream", Kind: "slack"}, errStreamRunner{})

	// Additional error branches in callTool, serveMCP, handleWebhook, listTools, saveCursor, updateInstanceStatus.
	if r2 := req(h, http.MethodGet, "/api/instances/missing/tools", ""); r2.Code != 404 {
		t.Fatalf("missing tools=%d", r2.Code)
	}
	if r2 := req(h, http.MethodPost, "/api/instances/sl-1/tools/call", `{bad`); r2.Code != 400 {
		t.Fatalf("bad callTool json=%d", r2.Code)
	}
	if r2 := req(h, http.MethodPost, "/api/instances/missing/mcp", `{}`); r2.Code != 404 {
		t.Fatalf("missing mcp=%d", r2.Code)
	}
	if r2 := req(h, http.MethodDelete, "/api/instances/sl-1/mcp", ""); r2.Code != 204 && r2.Code != 200 {
		t.Fatalf("proxy delete mcp=%d", r2.Code)
	}
	if r2 := req(h, http.MethodPost, "/api/instances/missing/webhook", `{}`); r2.Code != 404 {
		t.Fatalf("missing webhook=%d", r2.Code)
	}
	if r2 := req(h, http.MethodPost, "/api/instances/tg-new/test", ""); r2.Code != 200 {
		t.Fatalf("tg-new test=%d", r2.Code)
	}
	if _, err := srv.updateInstanceStatus(t.Context(), "missing", func(*domain.InstanceStatus) {}); err == nil {
		t.Fatal("expected missing instance status error")
	}
	if err := srv.saveCursor(t.Context(), "tg-new", &domain.SyncCursor{LastID: "c1"}, ""); err != nil {
		t.Fatalf("saveCursor insert=%v", err)
	}
	if err := srv.saveCursor(t.Context(), "tg-new", &domain.SyncCursor{LastID: "c2"}, ""); err != nil {
		t.Fatalf("saveCursor overwrite=%v", err)
	}
	if r2 := req(h, http.MethodDelete, "/api/instances/sl-1", ""); r2.Code != 204 {
		t.Fatalf("delete sl-1=%d", r2.Code)
	}

	// Verify Run loop & fail-fast configuration error guards.
	runCtx2, cancelRun2 := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancelRun2()
	srv.Run(runCtx2)

	badCfgSrv := New(&config.Config{}, reg, blobs, secrets, oauthMgr, pub, transport.NewClient(upstreamSrv.Client(), time.Second, 1<<20), slog.New(slog.DiscardHandler))
	badHandler := badCfgSrv.Handler()
	if r2 := req(badHandler, http.MethodPost, "/api/instances", `{}`); r2.Code != 400 {
		t.Fatalf("zero max_body_bytes=%d", r2.Code)
	}
	if r2 := req(badHandler, http.MethodPost, "/api/instances/tg-new/webhook", `{}`); r2.Code != 500 {
		t.Fatalf("zero max_webhook_body_bytes=%d", r2.Code)
	}
	if _, _, curErr := badCfgSrv.loadCursor(t.Context(), &domain.Instance{ID: "no-lookback"}); curErr == nil {
		t.Fatal("expected sync_lookback error")
	}
	if r2 := req(h, http.MethodPost, "/api/instances/missing/sync", ""); r2.Code != 404 {
		t.Fatalf("missing sync=%d", r2.Code)
	}
	if r2 := req(h, http.MethodPost, "/api/instances/tg-new/tools/call", `{"name":"send_msg","arguments":{}}`); r2.Code != 200 {
		t.Fatalf("tg-new tool call=%d %s", r2.Code, r2.Body.String())
	}
	if r2 := req(h, http.MethodPost, "/api/instances/tg-new/tools/call", `{"name":"nonexistent","arguments":{}}`); r2.Code != 502 {
		t.Fatalf("tg-new nonexistent tool=%d", r2.Code)
	}
}

type errStreamRunner struct{}

func (errStreamRunner) RunStream(context.Context, *domain.Instance, domain.AuthProvider, func(context.Context, *domain.NormalizedEvent) error) error {
	return errors.New("ws dropped")
}

func req(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	var r io.Reader = http.NoBody
	if body != "" {
		r = strings.NewReader(body)
	}
	httpReq := httptest.NewRequest(method, target, r)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httpReq)
	return rec
}
