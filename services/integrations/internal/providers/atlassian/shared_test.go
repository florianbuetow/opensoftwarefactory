package atlassian

import (
	"encoding/json"
	"testing"
)

import "opensoftwarefactory/integrations/internal/domain"

func TestAtlassianHelpers(t *testing.T) {
	t.Parallel()
	if _, err := AuthHeader(domain.AuthMaterial{}); err == nil {
		t.Fatal("expected empty credentials error")
	}
	basic, err := AuthHeader(domain.AuthMaterial{"email": "a@b.io", "api_token": "tok"})
	if err != nil || basic[:6] != "Basic " {
		t.Fatalf("AuthHeader=%q err=%v", basic, err)
	}
	cfg, err := Validate(json.RawMessage(`{"site_url":"https://acme.atlassian.net/","project_key":"PLAT"}`), domain.AuthMaterial{"pat": "p1"}, 60, "project_key", "")
	if err != nil || cfg.SiteURL != "https://acme.atlassian.net" || cfg.ScopeKey != "PLAT" {
		t.Fatalf("Validate=%+v err=%v", cfg, err)
	}
	up, err := BuildMCPUpstream(cfg, domain.AuthMaterial{"pat": "p1"}, "http://mcp-atlassian:9000/mcp", "jira")
	if err != nil || up.Headers["X-Atlassian-Product"] != "jira" {
		t.Fatalf("BuildMCPUpstream=%+v err=%v", up, err)
	}
	text := ExtractPlainText(map[string]any{
		"type":    "doc",
		"content": []any{map[string]any{"text": "Hello"}, map[string]any{"text": "world"}},
	})
	if text != "Hello world" {
		t.Fatalf("ExtractPlainText=%q", text)
	}
	if _, err := Validate(json.RawMessage(`{bad`), domain.AuthMaterial{"pat": "p"}, 60, "project_key", ""); err == nil {
		t.Fatal("expected invalid JSON error")
	}
	if _, err := Validate(json.RawMessage(`{"site_url":"https://a.net","mcp_url":"ftp://bad"}`), domain.AuthMaterial{"pat": "p"}, 60, "project_key", ""); err == nil {
		t.Fatal("expected invalid mcp_url error")
	}
	if _, err := Validate(json.RawMessage(`{"site_url":"https://a.net"}`), domain.AuthMaterial{"pat": "p"}, 0, "project_key", ""); err == nil {
		t.Fatal("expected non-positive poll interval error")
	}
}
