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
	mcpBasic, err := MCPAuthHeader(domain.AuthMaterial{"email": "a@b.io", "api_token": "tok"})
	if err != nil || mcpBasic != basic {
		t.Fatalf("MCPAuthHeader=%q err=%v", mcpBasic, err)
	}
	if got, keyErr := MCPAuthHeader(domain.AuthMaterial{"api_key": "service-key"}); keyErr != nil || got != "Bearer service-key" {
		t.Fatalf("service MCP auth=%q err=%v", got, keyErr)
	}
	cfg, err := Validate(json.RawMessage(`{"site_url":"https://acme.atlassian.net/","project_key":"PLAT"}`), domain.AuthMaterial{"email": "a@b.io", "api_token": "tok"}, 60, "project_key", "")
	if err != nil || cfg.SiteURL != "https://acme.atlassian.net" || cfg.ScopeKey != "PLAT" {
		t.Fatalf("Validate=%+v err=%v", cfg, err)
	}
	up, err := BuildMCPUpstream(domain.AuthMaterial{"api_key": "service-key"}, "https://mcp.atlassian.com/v2/mcp")
	if err != nil || up.URL != "https://mcp.atlassian.com/v2/mcp" || up.Headers["Authorization"] != "Bearer service-key" || len(up.Headers) != 1 {
		t.Fatalf("BuildMCPUpstream=%+v err=%v", up, err)
	}
	text := ExtractPlainText(map[string]any{
		"type":    "doc",
		"content": []any{map[string]any{"text": "Hello"}, map[string]any{"text": "world"}},
	})
	if text != "Hello world" {
		t.Fatalf("ExtractPlainText=%q", text)
	}
	if _, err := Validate(json.RawMessage(`{bad`), domain.AuthMaterial{"email": "a", "api_token": "p"}, 60, "project_key", ""); err == nil {
		t.Fatal("expected invalid JSON error")
	}
	if _, err := Validate(json.RawMessage(`{"site_url":"https://a.net","mcp_url":"https://elsewhere.test/mcp"}`), domain.AuthMaterial{"email": "a", "api_token": "p"}, 60, "project_key", ""); err == nil {
		t.Fatal("expected per-instance mcp_url error")
	}
	if _, err := Validate(json.RawMessage(`{"site_url":"https://a.net"}`), domain.AuthMaterial{"email": "a", "api_token": "p"}, 0, "project_key", ""); err == nil {
		t.Fatal("expected non-positive poll interval error")
	}
	if _, err := Validate(json.RawMessage(`{"site_url":"https://a.net"}`), domain.AuthMaterial{"pat": "data-center-only"}, 60, "project_key", ""); err == nil {
		t.Fatal("expected unsupported MCP credentials error")
	}
}
