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
	if _, configured := in["mcp_url"]; configured {
		return Config{}, errors.New("mcp_url is service configuration and cannot be set per instance")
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
	if _, err := MCPAuthHeader(auth); err != nil {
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
		PollIntervalSeconds: pollSec,
	}, nil
}

// AuthHeader returns the HTTP Authorization header for REST polling.
func AuthHeader(auth domain.AuthMaterial) (string, error) {
	if pat := strings.TrimSpace(auth["pat"]); pat != "" {
		return "Bearer " + pat, nil
	}
	return basicAuth(auth)
}

func basicAuth(auth domain.AuthMaterial) (string, error) {
	email, token := strings.TrimSpace(auth["email"]), strings.TrimSpace(auth["api_token"])
	if email == "" || token == "" {
		return "", errors.New("missing Atlassian email or api_token for Basic authentication")
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(email+":"+token)), nil
}

// MCPAuthHeader returns an authentication header accepted by Atlassian's official MCP server.
func MCPAuthHeader(auth domain.AuthMaterial) (string, error) {
	if key := strings.TrimSpace(auth["api_key"]); key != "" {
		return "Bearer " + key, nil
	}
	return basicAuth(auth)
}

// BuildMCPUpstream constructs an authenticated connection to the configured official endpoint.
func BuildMCPUpstream(auth domain.AuthMaterial, configuredMCPURL string) (domain.MCPUpstream, error) {
	url, err := shared.ResolveHTTPURL("", configuredMCPURL)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	header, err := MCPAuthHeader(auth)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	return domain.MCPUpstream{
		URL:     url,
		Headers: map[string]string{"Authorization": header},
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
