// Package trello implements the official Trello MCP connector.
package trello

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/config"
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/mcp"
	"opensoftwarefactory/integrations/internal/transport"
)

// Provider proxies the official Trello MCP server and handles its OAuth public-client flow.
type Provider struct {
	tc  *transport.Client
	cfg *config.Config
}

// New constructs the Trello provider from service configuration.
func New(tc *transport.Client, cfg *config.Config) *Provider { return &Provider{tc: tc, cfg: cfg} }

// Kind returns the connector identifier.
func (p *Provider) Kind() string { return "trello" }

// Metadata advertises the official Trello MCP connector.
func (p *Provider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{
		Kind: "trello", DisplayName: "Trello", Mode: "proxy",
		Description: "Official Trello MCP server with workspace-scoped OAuth access",
		// Trello does not publish stable tool identifiers. The operator selects exact
		// names after authenticated discovery instead of trusting guessed names.
		ConfigFields: []domain.FieldSpec{{Name: "client_id", Label: "OAuth client ID or authorization URL", Type: "text", Placeholder: "Automatic registration", Tip: "Public PKCE client. Callback URL: " + p.cfg.TrelloRedirectURL}},
		Allowlist:    []string{},
		Denylist:     []string{},
	}
}

type connectorConfig struct {
	ClientID string `json:"client_id,omitempty"`
}

var publicClientID = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// ValidateConfig stores only the public client ID. Never reuse pasted state,
// challenges, scopes, destinations or redirect URLs.
func (p *Provider) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	var fields map[string]string
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("expected a Trello configuration object")
	}
	id := strings.TrimSpace(fields["client_id"])
	delete(fields, "client_id")
	if len(fields) != 0 {
		return nil, errors.New("only client_id is supported for Trello")
	}
	if id != "" && !publicClientID.MatchString(id) {
		u, err := url.Parse(id)
		if err != nil || u.User != nil || u.Fragment != "" || u.Scheme+"://"+u.Host+u.Path != p.cfg.TrelloAuthorizeURL {
			return nil, errors.New("enter a public client ID or an Atlassian authorization URL")
		}
		q := u.Query()
		if q.Get("redirect_uri") != p.cfg.TrelloRedirectURL {
			return nil, fmt.Errorf("set your Trello callback URL to %s", p.cfg.TrelloRedirectURL)
		}
		id = q.Get("client_id")
		if len(q["client_id"]) != 1 || !publicClientID.MatchString(id) || q.Has("client_secret") {
			return nil, errors.New("a public Trello client ID is required")
		}
	}
	if len(auth) > 0 && strings.TrimSpace(auth["access_token"]) == "" {
		return nil, errors.New("connector authorization is incomplete for Trello OAuth")
	}
	if id != "" && len(auth) > 0 && auth["client_id"] != id {
		return nil, errors.New("use a new connector for a different authorized Trello client")
	}
	return json.Marshal(connectorConfig{ClientID: id})
}

// MCPTarget returns the official Trello streamable HTTP MCP endpoint.
func (p *Provider) MCPTarget(ctx context.Context, _ json.RawMessage, auth domain.AuthProvider) (domain.MCPUpstream, error) {
	mat, err := auth.Material(ctx)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	token := strings.TrimSpace(mat["access_token"])
	if token == "" {
		return domain.MCPUpstream{}, errors.New("missing Trello OAuth authorization")
	}
	return domain.MCPUpstream{
		URL: p.cfg.TrelloMCPURL, Headers: map[string]string{"Authorization": "Bearer " + token}, Secrets: mat.Secrets(),
	}, nil
}

// TestConnection verifies the access token by listing official Trello MCP tools.
func (p *Provider) TestConnection(ctx context.Context, raw json.RawMessage, auth domain.AuthMaterial) (domain.ProbeResult, error) {
	if _, err := p.ValidateConfig(raw, auth); err != nil {
		return domain.ProbeResult{}, err
	}
	if strings.TrimSpace(auth["access_token"]) == "" {
		return domain.ProbeResult{}, errors.New("connector authorization is incomplete for Trello OAuth")
	}
	upstream := domain.MCPUpstream{
		URL: p.cfg.TrelloMCPURL, Headers: map[string]string{"Authorization": "Bearer " + auth["access_token"]}, Secrets: auth.Secrets(),
	}
	tools, err := mcp.ProbeUpstream(ctx, p.tc, upstream)
	if err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	// A generic Atlassian token can return a Jira/Confluence catalog here.
	for _, tool := range tools {
		name := strings.ToLower(tool.Name)
		if strings.Contains(name, "trello") || strings.Contains(name, "board") || strings.Contains(name, "card") {
			return domain.ProbeResult{OK: true, Identity: "Trello", Detail: fmt.Sprintf("Authenticated with %d MCP tools", len(tools))}, nil
		}
	}
	return domain.ProbeResult{}, errors.New("no Trello board or card tools found. Use automatic MCP registration and authorize a workspace with Trello access")
}

// Start uses the configured public client or registers one when the operator chose automatic registration.
func (p *Provider) Start(ctx context.Context, raw json.RawMessage, state, challenge string) (authorizeURL, clientID string, err error) {
	if strings.TrimSpace(state) == "" || strings.TrimSpace(challenge) == "" {
		return "", "", errors.New("OAuth state and PKCE challenge are required")
	}
	var cfg connectorConfig
	if decodeErr := json.Unmarshal(raw, &cfg); decodeErr != nil {
		return "", "", decodeErr
	}
	clientID = cfg.ClientID
	scopes := p.cfg.TrelloPublicClientScopes
	if clientID == "" {
		// Partial scope sets can block MCP consent or silently drop writes.
		scopes = p.cfg.TrelloScopes
		request := map[string]any{
			"client_name": "Open Software Factory", "redirect_uris": []string{p.cfg.TrelloRedirectURL},
			"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
			"token_endpoint_auth_method": "none", "scope": p.cfg.TrelloScopes,
		}
		var response map[string]any
		if _, err = p.tc.DoJSON(ctx, http.MethodPost, p.cfg.TrelloRegistrationURL, nil, request, &response); err != nil {
			return "", "", fmt.Errorf("registering Trello OAuth client: %w", err)
		}
		clientID, _ = response["client_id"].(string)
		if strings.TrimSpace(clientID) == "" {
			return "", "", errors.New("missing client_id in Trello registration")
		}
	}
	values := url.Values{
		"client_id": {clientID}, "redirect_uri": {p.cfg.TrelloRedirectURL}, "response_type": {"code"}, "prompt": {"consent"},
		"scope": {scopes}, "state": {state}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}, "resource": {p.cfg.TrelloMCPURL},
	}
	return p.cfg.TrelloAuthorizeURL + "?" + values.Encode(), clientID, nil
}

// Exchange trades an OAuth authorization code for durable auth material.
func (p *Provider) Exchange(ctx context.Context, clientID, code, verifier string) (domain.AuthMaterial, error) {
	if strings.TrimSpace(clientID) == "" || strings.TrimSpace(code) == "" || strings.TrimSpace(verifier) == "" {
		return nil, errors.New("client_id, authorization code, and PKCE verifier are required")
	}
	values := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {p.cfg.TrelloRedirectURL}, "resource": {p.cfg.TrelloMCPURL},
	}
	return p.token(ctx, clientID, values, nil)
}

// Refresh obtains a new Trello access token using the stored refresh token.
func (p *Provider) Refresh(ctx context.Context, current domain.AuthMaterial) (domain.AuthMaterial, error) {
	clientID, refreshToken := strings.TrimSpace(current["client_id"]), strings.TrimSpace(current["refresh_token"])
	if clientID == "" || refreshToken == "" {
		return nil, errors.New("missing Trello client_id or refresh_token")
	}
	values := url.Values{
		"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refreshToken}, "resource": {p.cfg.TrelloMCPURL},
	}
	return p.token(ctx, clientID, values, current)
}

func (p *Provider) token(ctx context.Context, clientID string, values url.Values, previous domain.AuthMaterial) (domain.AuthMaterial, error) {
	response, err := p.tc.Do(ctx, http.MethodPost, p.cfg.TrelloTokenURL,
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(values.Encode()),
		values.Get("code"), values.Get("code_verifier"), values.Get("refresh_token"))
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("unexpected Trello OAuth token endpoint status %d", response.StatusCode)
	}
	var token map[string]any
	if err = json.Unmarshal(response.Body, &token); err != nil {
		return nil, fmt.Errorf("decoding Trello OAuth token: %w", err)
	}
	accessToken, _ := token["access_token"].(string)
	refreshToken, _ := token["refresh_token"].(string)
	tokenType, _ := token["token_type"].(string)
	scope, _ := token["scope"].(string)
	expiresFloat, _ := token["expires_in"].(float64)
	expiresIn := int(expiresFloat)
	if strings.TrimSpace(accessToken) == "" || expiresIn <= 0 {
		return nil, errors.New("incomplete Trello token response")
	}
	if refreshToken == "" && previous != nil {
		refreshToken = previous["refresh_token"]
	}
	if strings.TrimSpace(refreshToken) == "" {
		return nil, errors.New("missing refresh_token in Trello token response")
	}
	return domain.AuthMaterial{
		"access_token": accessToken, "refresh_token": refreshToken, "client_id": clientID,
		"token_type": tokenType, "scope": scope, "expires_in": strconv.Itoa(expiresIn),
		"expires_at": time.Now().UTC().Add(time.Duration(expiresIn) * time.Second).Format(time.RFC3339),
	}, nil
}
