package jira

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

func TestJiraProviderPollMCPAndWebhook(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/3/myself":
			_, _ = io.WriteString(w, `{"accountId":"acc-bot","displayName":"Factory Jira Bot"}`)
		case "/rest/api/3/search/jql":
			_, _ = io.WriteString(w, `{"issues":[
				{"id":"100","key":"PLAT-1","fields":{"summary":"Broken pod","description":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Please @factory investigate"}]}]},"created":"2026-12-03T10:01:00Z","updated":"2026-12-03T10:02:00Z","labels":["p1"],"project":{"key":"PLAT"},"status":{"name":"Open"},"creator":{"accountId":"acc-user","displayName":"Bob"}}}
			]}`)
		case "/mcp":
			if r.Header.Get("Authorization") != "Basic Ym90QGFjbWUuaW86dG9rLTE=" || r.Header.Get("X-Atlassian-Product") != "" || r.Header.Get("X-Atlassian-Site-Url") != "" {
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
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"searchJiraIssuesUsingJql","description":"search","inputSchema":{"type":"object"}}]}}`)
			}
		}
	}))
	t.Cleanup(srv.Close)

	p := New(transport.NewClient(srv.Client(), 5*time.Second, 1<<20), srv.URL+"/mcp", "@factory", 60)
	meta := p.Metadata()
	if meta.Kind != "jira" || meta.Allowlist[0] != "searchJiraIssuesUsingJql" || meta.Denylist[0] != "deleteJiraIssue" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	cfgRaw, err := p.ValidateConfig(json.RawMessage(`{"site_url":"`+srv.URL+`","project_key":"PLAT"}`), domain.AuthMaterial{"email": "bot@acme.io", "api_token": "tok-1"})
	if err != nil {
		t.Fatalf("ValidateConfig err=%v", err)
	}
	probe, err := p.TestConnection(t.Context(), cfgRaw, domain.AuthMaterial{"email": "bot@acme.io", "api_token": "tok-1"})
	if err != nil || !probe.OK || probe.BotID != "acc-bot" {
		t.Fatalf("TestConnection=%+v err=%v", probe, err)
	}
	up, err := p.MCPTarget(t.Context(), cfgRaw, staticAuth{"api_key": "service-key"})
	if err != nil || up.Headers["Authorization"] != "Bearer service-key" || len(up.Headers) != 1 {
		t.Fatalf("MCPTarget=%+v err=%v", up, err)
	}
	inst := &domain.Instance{ID: "jira-1", Kind: "jira", Config: cfgRaw}
	events, next, err := p.Poll(t.Context(), inst, staticAuth{"email": "bot@acme.io", "api_token": "tok-1"}, &domain.SyncCursor{Cursor: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)})
	if err != nil || len(events) != 1 || events[0].EventType != "mention" || next.LastID != "PLAT-1" {
		t.Fatalf("Poll=%+v next=%+v err=%v", events, next, err)
	}
	whEvents, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{}, map[string]string{}, []byte(`{"webhookEvent":"jira:issue_created","timestamp":1700000000000,"user":{"accountId":"u1","displayName":"Bob"},"issue":{"id":"101","key":"PLAT-2","fields":{"summary":"Alert","description":"plain","project":{"key":"PLAT"},"status":{"name":"Open"}}}}`))
	if err != nil || len(whEvents) != 1 || whEvents[0].EventType != "issue.created" || whEvents[0].Target.ItemID != "PLAT-2" {
		t.Fatalf("ParseWebhook=%+v err=%v", whEvents, err)
	}
	if _, err := p.ValidateConfig(json.RawMessage(`{"site_url":"ftp://bad"}`), domain.AuthMaterial{"email": "a", "api_token": "p"}); err == nil {
		t.Fatal("expected site_url error")
	}
	if _, err := p.ValidateConfig(json.RawMessage(`{"site_url":"https://a.atlassian.net","mcp_url":"https://other/mcp"}`), domain.AuthMaterial{"email": "a", "api_token": "p"}); err == nil {
		t.Fatal("expected per-instance mcp_url error")
	}
	if _, err := p.MCPTarget(t.Context(), json.RawMessage(`{"site_url":"https://a.atlassian.net","mcp_url":"https://other/mcp"}`), staticAuth{"api_key": "key"}); err == nil {
		t.Fatal("expected stored mcp_url override error")
	}
	if _, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"webhook_secret": "s"}, map[string]string{"x-hub-signature": "bad"}, []byte(`{}`)); err == nil {
		t.Fatal("expected webhook signature error")
	}
}
