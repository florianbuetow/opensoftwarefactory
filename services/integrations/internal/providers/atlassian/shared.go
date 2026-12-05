// Package atlassian shares authentication, configuration validation, and MCP proxy helpers for Jira and Confluence.
package atlassian

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/providers/shared"
	"opensoftwarefactory/integrations/internal/transport"
)

// Config holds normalized settings common to Jira and Confluence connector instances.
type Config struct {
	SiteURL             string `json:"site_url"`
	ScopeKey            string `json:"scope_key,omitempty"`
	MCPURL              string `json:"mcp_url,omitempty"`
	PollIntervalSeconds int    `json:"poll_interval_seconds"`
}

// Validate parses common Atlassian configuration and verifies either email+api_token or pat is provided.
func Validate(raw json.RawMessage, auth domain.AuthMaterial, defaultPollSeconds int, scopeField, rawScope string) (Config, error) {
	var in map[string]any
	if err := json.Unmarshal(raw, &in); err != nil {
		return Config{}, errors.New("config must be valid JSON")
	}
	siteRaw, _ := in["site_url"].(string)
	siteURL := strings.TrimRight(strings.TrimSpace(siteRaw), "/")
	if _, err := transport.ValidateHTTPURL(siteURL); err != nil {
		return Config{}, errors.New("site_url must be a valid http or https URL")
	}
	mcpRaw, _ := in["mcp_url"].(string)
	if strings.TrimSpace(mcpRaw) != "" {
		if _, err := transport.ValidateHTTPURL(mcpRaw); err != nil {
			return Config{}, errors.New("mcp_url must be a valid http or https URL")
		}
	}
	pollSec := defaultPollSeconds
	if v, ok := in["poll_interval_seconds"].(float64); ok && int(v) > 0 {
		pollSec = int(v)
	}
	if pollSec <= 0 {
		return Config{}, errors.New("poll_interval_seconds must be positive")
	}

	if _, err := AuthHeader(auth); err != nil {
		return Config{}, err
	}
	scope := strings.TrimSpace(rawScope)
	if scope == "" && scopeField != "" {
		if s, ok := in[scopeField].(string); ok {
			scope = strings.TrimSpace(s)
		}
	}
	return Config{
		SiteURL:             siteURL,
		ScopeKey:            scope,
		MCPURL:              strings.TrimRight(strings.TrimSpace(mcpRaw), "/"),
		PollIntervalSeconds: pollSec,
	}, nil
}

// AuthHeader returns the HTTP Authorization header value for Atlassian REST and MCP requests.
func AuthHeader(auth domain.AuthMaterial) (string, error) {
	email := strings.TrimSpace(auth["email"])
	token := strings.TrimSpace(auth["api_token"])
	pat := strings.TrimSpace(auth["pat"])
	if pat != "" {
		return "Bearer " + pat, nil
	}
	if email == "" || token == "" {
		return "", errors.New("email and api_token (or pat) secrets are required")
	}
	creds := base64.StdEncoding.EncodeToString([]byte(email + ":" + token))
	return "Basic " + creds, nil
}

// BuildMCPUpstream constructs the MCPUpstream targeting the shared mcp-atlassian server with per-instance headers.
func BuildMCPUpstream(cfg Config, auth domain.AuthMaterial, fallbackMCPURL, product string) (domain.MCPUpstream, error) {
	url, err := shared.ResolveHTTPURL(cfg.MCPURL, fallbackMCPURL)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	header, err := AuthHeader(auth)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	headers := map[string]string{
		"Authorization":        header,
		"X-Atlassian-Site-Url": cfg.SiteURL,
		"X-Atlassian-Product":  product,
	}
	switch product {
	case "jira":
		headers["X-Atlassian-Jira-Url"] = cfg.SiteURL
	case "confluence":
		headers["X-Atlassian-Confluence-Url"] = strings.TrimRight(cfg.SiteURL, "/") + "/wiki"
	}
	return domain.MCPUpstream{
		URL:     url,
		Headers: headers,
		Secrets: auth.Secrets(),
	}, nil
}

// ExtractPlainText extracts readable plain text from plain strings or Atlassian Document Format (ADF) JSON.
func ExtractPlainText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s := strings.TrimSpace(ExtractPlainText(item)); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " ")
	case map[string]any:
		if t, ok := x["text"].(string); ok && t != "" {
			return t
		}
		if content, ok := x["content"]; ok {
			return ExtractPlainText(content)
		}
	}
	return ""
}
