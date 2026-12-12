package confluence

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestConfluenceProviderPollMCPAndWebhook(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wiki/rest/api/user/current":
			_, _ = io.WriteString(w, `{"accountId":"conf-bot","displayName":"Confluence Bot"}`)
		case "/wiki/rest/api/content/search":
			_, _ = io.WriteString(w, `{"results":[{"id":"42","type":"page","title":"Runbook","space":{"key":"ENG"},"version":{"number":1,"when":"2026-12-03T10:02:00Z","by":{"accountId":"u1","displayName":"Alice"}},"body":{"storage":{"value":"Updated doc"}},"_links":{"webui":"/spaces/ENG/pages/42"}}]}`)
		case "/mcp":
			if r.Header.Get("Authorization") != "Basic Ym90QGFjbWUuaW86dG9rLTE=" || r.Header.Get("X-Atlassian-Product") != "" || r.Header.Get("X-Atlassian-Confluence-Url") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "initialize":
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}`)
			case "tools/list":
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"getConfluenceContent","description":"search","inputSchema":{"type":"object"}}]}}`)
			}
		}
	}))
	t.Cleanup(srv.Close)

	p := New(transport.NewClient(srv.Client(), 5*time.Second, 1<<20), srv.URL+"/mcp", "@factory", 60)
	meta := p.Metadata()
	if meta.Kind != "confluence" || meta.Allowlist[0] != "getConfluenceContent" || meta.Denylist[0] != "deleteConfluenceContent" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	cfgRaw, err := p.ValidateConfig(json.RawMessage(`{"site_url":"`+srv.URL+`","space_key":"ENG"}`), domain.AuthMaterial{"email": "bot@acme.io", "api_token": "tok-1"})
	if err != nil {
		t.Fatalf("ValidateConfig err=%v", err)
	}
	probe, err := p.TestConnection(t.Context(), cfgRaw, domain.AuthMaterial{"email": "bot@acme.io", "api_token": "tok-1"})
	if err != nil || !probe.OK || probe.BotID != "conf-bot" {
		t.Fatalf("TestConnection=%+v err=%v", probe, err)
	}
	inst := &domain.Instance{ID: "conf-1", Kind: "confluence", Config: cfgRaw}
	events, _, err := p.Poll(t.Context(), inst, staticAuth{"email": "bot@acme.io", "api_token": "tok-1"}, &domain.SyncCursor{Cursor: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)})
	if err != nil || len(events) != 1 || events[0].EventType != "page.created" || events[0].Target.Project != "ENG" {
		t.Fatalf("Poll=%+v err=%v", events, err)
	}
	whEvents, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{}, map[string]string{}, []byte(`{"event":"comment_created","timestamp":1700000000000,"userAccountId":"u2","userName":"Eve","page":{"id":"99","title":"ADR","spaceKey":"ENG","body":"@factory check this"}}`))
	if err != nil || len(whEvents) != 1 || whEvents[0].EventType != "mention" {
		t.Fatalf("ParseWebhook=%+v err=%v", whEvents, err)
	}
	up, err := p.MCPTarget(t.Context(), cfgRaw, staticAuth{"email": "bot@acme.io", "api_token": "tok-1"})
	if err != nil || up.Headers["Authorization"] != "Basic Ym90QGFjbWUuaW86dG9rLTE=" || len(up.Headers) != 1 {
		t.Fatalf("MCPTarget=%+v err=%v", up, err)
	}
	if _, err := p.ValidateConfig(json.RawMessage(`{"site_url":"ftp://bad"}`), domain.AuthMaterial{"email": "a", "api_token": "p"}); err == nil {
		t.Fatal("expected invalid site_url error")
	}
	if _, err := p.ValidateConfig(json.RawMessage(`{"site_url":"https://a.atlassian.net","mcp_url":"https://other/mcp"}`), domain.AuthMaterial{"email": "a", "api_token": "p"}); err == nil {
		t.Fatal("expected per-instance mcp_url error")
	}
	if _, err := p.MCPTarget(t.Context(), json.RawMessage(`{"site_url":"https://a.atlassian.net","mcp_url":"https://other/mcp"}`), staticAuth{"api_key": "key"}); err == nil {
		t.Fatal("expected stored mcp_url override error")
	}
	if evs, whErr := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{}, map[string]string{}, []byte(`{"event":"page_created","page":{"id":"100","title":"Spec","spaceKey":"OTHER","body":"x"}}`)); whErr != nil || len(evs) != 0 {
		t.Fatalf("expected OTHER space filtered out, got %+v err=%v", evs, whErr)
	}
	if _, whErr := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"webhook_secret": "s"}, map[string]string{"x-hub-signature": "bad"}, []byte(`{}`)); whErr == nil {
		t.Fatal("expected bad confluence webhook signature error")
	}
}
