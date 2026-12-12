// Package confluence implements the Confluence connector via official Atlassian MCP, CQL polling, and webhooks.
package confluence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/intake"
	"opensoftwarefactory/integrations/internal/mcp"
	"opensoftwarefactory/integrations/internal/providers/atlassian"
	"opensoftwarefactory/integrations/internal/providers/shared"
	"opensoftwarefactory/integrations/internal/transport"
)

const (
	providerKind        = "confluence"
	eventPageCreated    = "page.created"
	eventPageUpdated    = "page.updated"
	eventCommentCreated = "comment.created"
	eventMention        = "mention"
)

// Provider implements Confluence upstream MCP proxying, CQL polling, and webhook ingestion.
type Provider struct {
	tc              *transport.Client
	atlassianMCPURL string
	mentionHandle   string
	defaultPoll     int
}

// New constructs a Confluence provider configured from integrations YAML settings.
func New(tc *transport.Client, atlassianMCPURL, mentionHandle string, defaultPollSeconds int) *Provider {
	return &Provider{
		tc:              tc,
		atlassianMCPURL: strings.TrimRight(strings.TrimSpace(atlassianMCPURL), "/"),
		mentionHandle:   strings.TrimSpace(mentionHandle),
		defaultPoll:     defaultPollSeconds,
	}
}

// Kind returns the canonical connector identifier.
func (p *Provider) Kind() string { return providerKind }

// Metadata advertises Confluence UI schema, event types, and recommended MCP gateway tool rules.
func (p *Provider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{
		Kind:        p.Kind(),
		DisplayName: "Confluence",
		Mode:        "proxy",
		Description: "Official Atlassian MCP for Confluence Cloud with CQL delta polling and webhooks",
		EventTypes:  []string{eventPageCreated, eventPageUpdated, eventCommentCreated, eventMention},
		Allowlist:   []string{"getConfluenceContent", "createConfluenceContent", "updateConfluenceContent"},
		Denylist:    []string{"deleteConfluenceContent", "deleteConfluenceComment", "deleteConfluenceSpace"},
		ConfigFields: []domain.FieldSpec{
			{Name: "site_url", Label: "Confluence site URL", Type: "url", Placeholder: "https://acme.atlassian.net", Tip: "Base Atlassian site URL hosting this Confluence instance", Required: true},
			{Name: "space_key", Label: "Space key", Type: "text", Placeholder: "ENG", Tip: "Optional Confluence space key limiting polled pages and comments"},
			{Name: "poll_interval_seconds", Label: "Poll interval", Type: "minutes", Placeholder: "5", Tip: "How often this connector queries CQL for changed Confluence content"},
		},
		SecretFields: []domain.FieldSpec{
			{Name: "api_key", Label: "Atlassian service account API key", Type: "password", Tip: "Optional service account API key for official Atlassian MCP", Secret: true},
			{Name: "email", Label: "Atlassian account email", Type: "text", Tip: "Email paired with an Atlassian API token for Basic auth", Secret: true},
			{Name: "api_token", Label: "Atlassian API token", Type: "password", Tip: "Atlassian Cloud API token with Confluence read/write scopes", Secret: true},
			{Name: "pat", Label: "Data Center PAT", Type: "password", Tip: "Optional Confluence Server/Data Center personal access token", Secret: true},
			{Name: "webhook_secret", Label: "Webhook secret", Type: "password", Tip: "Optional HMAC-SHA256 webhook verification secret", Secret: true},
		},
	}
}

// ValidateConfig validates Confluence configuration JSON and credentials.
func (p *Provider) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	var parsed struct {
		SpaceKey string `json:"space_key"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, errors.New("config must be valid JSON")
	}
	cfg, err := atlassian.Validate(raw, auth, p.defaultPoll, "space_key", parsed.SpaceKey)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		SiteURL             string `json:"site_url"`
		SpaceKey            string `json:"space_key,omitempty"`
		PollIntervalSeconds int    `json:"poll_interval_seconds"`
	}{
		SiteURL:             cfg.SiteURL,
		SpaceKey:            cfg.ScopeKey,
		PollIntervalSeconds: cfg.PollIntervalSeconds,
	})
}

// MCPTarget directs mcp-gateway traffic to the configured official Atlassian endpoint.
func (p *Provider) MCPTarget(ctx context.Context, raw json.RawMessage, auth domain.AuthProvider) (domain.MCPUpstream, error) {
	_, err := decodeConfig(raw)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	mat, err := auth.Material(ctx)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	return atlassian.BuildMCPUpstream(mat, p.atlassianMCPURL)
}

// TestConnection verifies /wiki/rest/api/user/current and probes upstream MCP tools/list.
func (p *Provider) TestConnection(ctx context.Context, raw json.RawMessage, auth domain.AuthMaterial) (domain.ProbeResult, error) {
	cfg, err := decodeConfig(raw)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	header, err := atlassian.AuthHeader(auth)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	var current struct {
		AccountID   string `json:"accountId"`
		DisplayName string `json:"displayName"`
	}
	if _, doErr := p.tc.DoJSON(ctx, http.MethodGet, cfg.SiteURL+"/wiki/rest/api/user/current", map[string]string{
		"Authorization": header,
		"Accept":        "application/json",
	}, nil, &current, auth.Secrets()...); doErr != nil {
		return domain.ProbeResult{OK: false, Detail: doErr.Error()}, doErr
	}
	upstream, err := atlassian.BuildMCPUpstream(auth, p.atlassianMCPURL)
	if err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	tools, err := mcp.ProbeUpstream(ctx, p.tc, upstream)
	if err != nil {
		return domain.ProbeResult{OK: false, BotID: current.AccountID, Identity: current.DisplayName, Detail: err.Error()}, err
	}
	return domain.ProbeResult{
		OK:       true,
		BotID:    current.AccountID,
		Identity: current.DisplayName,
		Detail:   fmt.Sprintf("Authenticated as %s (%d MCP tools)", current.DisplayName, len(tools)),
	}, nil
}

// Poll runs an incremental CQL search from cursor and emits normalized Confluence events.
func (p *Provider) Poll(ctx context.Context, inst *domain.Instance, auth domain.AuthProvider, cursor *domain.SyncCursor) ([]*domain.NormalizedEvent, *domain.SyncCursor, error) {
	cfg, err := decodeConfig(inst.Config)
	if err != nil {
		return nil, cursor, err
	}
	mat, err := auth.Material(ctx)
	if err != nil {
		return nil, cursor, err
	}
	header, err := atlassian.AuthHeader(mat)
	if err != nil {
		return nil, cursor, err
	}
	headers := map[string]string{"Authorization": header, "Accept": "application/json"}

	var current struct {
		AccountID string `json:"accountId"`
	}
	if _, userErr := p.tc.DoJSON(ctx, http.MethodGet, cfg.SiteURL+"/wiki/rest/api/user/current", headers, nil, &current, mat.Secrets()...); userErr != nil {
		return nil, cursor, userErr
	}

	since := cursor.Cursor
	if since.IsZero() {
		since = time.Now().UTC().Add(-10 * time.Minute)
	}
	cql := fmt.Sprintf(`lastModified >= %q`, since.UTC().Format("2006-01-02 15:04"))
	if cfg.ScopeKey != "" {
		cql = fmt.Sprintf(`space = %q AND %s`, cfg.ScopeKey, cql)
	}

	var searchResp struct {
		Results []struct {
			ID    string `json:"id"`
			Type  string `json:"type"`
			Title string `json:"title"`
			Space struct {
				Key string `json:"key"`
			} `json:"space"`
			Body struct {
				Storage struct {
					Value string `json:"value"`
				} `json:"storage"`
			} `json:"body"`
			Links struct {
				WebUI string `json:"webui"`
			} `json:"_links"`
			Version struct {
				By *struct {
					AccountID   string `json:"accountId"`
					DisplayName string `json:"displayName"`
				} `json:"by"`
				When   string `json:"when"`
				Number int    `json:"number"`
			} `json:"version"`
		} `json:"results"`
	}
	searchURL := cfg.SiteURL + "/wiki/rest/api/content/search?limit=50&expand=space,version,body.storage&cql=" + url.QueryEscape(cql)
	if _, doErr := p.tc.DoJSON(ctx, http.MethodGet, searchURL, headers, nil, &searchResp, mat.Secrets()...); doErr != nil {
		return nil, cursor, doErr
	}

	maxTS := since
	events := make([]*domain.NormalizedEvent, 0, len(searchResp.Results))
	for i := range searchResp.Results {
		item := &searchResp.Results[i]
		when := shared.ParseTimestamp(item.Version.When, since)
		if when.After(maxTS) {
			maxTS = when
		}
		evType := eventPageUpdated
		switch {
		case item.Type == "comment":
			evType = eventCommentCreated
		case item.Version.Number <= 1:
			evType = eventPageCreated
		}
		if shared.ContainsMention(item.Title+"\n"+item.Body.Storage.Value, p.mentionHandle) {
			evType = eventMention
		}
		actor := domain.EventActor{}
		if item.Version.By != nil {
			actor.ID = item.Version.By.AccountID
			actor.Name = item.Version.By.DisplayName
			actor.IsBot = current.AccountID != "" && item.Version.By.AccountID == current.AccountID
		}
		pageURL := cfg.SiteURL + "/wiki" + item.Links.WebUI
		if strings.HasPrefix(item.Links.WebUI, "http") {
			pageURL = item.Links.WebUI
		}
		raw, marshalErr := json.Marshal(item)
		if marshalErr != nil {
			return nil, cursor, marshalErr
		}
		events = append(events, &domain.NormalizedEvent{
			EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, item.ID, fmt.Sprintf("%d", item.Version.Number), evType),
			Kind:        p.Kind(),
			InstanceID:  inst.ID,
			EventType:   evType,
			OccurredAt:  when,
			Title:       item.Title,
			Body:        item.Body.Storage.Value,
			Instruction: item.Title + "\n\n" + item.Body.Storage.Value,
			Actor:       actor,
			Target: domain.EventTarget{
				Workspace: cfg.SiteURL,
				Project:   item.Space.Key,
				ItemID:    item.ID,
				URL:       pageURL,
			},
			Raw: raw,
		})
	}
	cursor.Cursor = maxTS
	return events, cursor, nil
}

// ParseWebhook verifies optional X-Hub-Signature and normalizes Confluence webhook payloads.
func (p *Provider) ParseWebhook(_ context.Context, inst *domain.Instance, auth domain.AuthMaterial, headers map[string]string, body []byte) ([]*domain.NormalizedEvent, error) {
	if secret := strings.TrimSpace(auth["webhook_secret"]); secret != "" {
		if !shared.VerifyHMACSHA256Hex(secret, body, headers["x-hub-signature"]) {
			return nil, errors.New("invalid X-Hub-Signature header")
		}
	}
	cfg, err := decodeConfig(inst.Config)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Page *struct {
			ID       string `json:"id"`
			Title    string `json:"title"`
			SpaceKey string `json:"spaceKey"`
			Self     string `json:"self"`
			Body     string `json:"body"`
		} `json:"page"`
		Event       string `json:"event"`
		UserAccount string `json:"userAccountId"`
		UserName    string `json:"userName"`
		Timestamp   int64  `json:"timestamp"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("invalid Confluence webhook JSON: %w", err)
	}
	if payload.Page == nil {
		return nil, nil
	}
	if cfg.ScopeKey != "" && payload.Page.SpaceKey != "" && !strings.EqualFold(cfg.ScopeKey, payload.Page.SpaceKey) {
		return nil, nil
	}
	evType := eventPageUpdated
	switch payload.Event {
	case "page_created":
		evType = eventPageCreated
	case "comment_created":
		evType = eventCommentCreated
	}
	if shared.ContainsMention(payload.Page.Title+"\n"+payload.Page.Body, p.mentionHandle) {
		evType = eventMention
	}
	occurred := time.Now().UTC()
	if payload.Timestamp > 0 {
		occurred = time.UnixMilli(payload.Timestamp).UTC()
	}
	return []*domain.NormalizedEvent{{
		EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, payload.Page.ID, fmt.Sprintf("%d", payload.Timestamp), evType),
		Kind:        p.Kind(),
		InstanceID:  inst.ID,
		EventType:   evType,
		OccurredAt:  occurred,
		Title:       payload.Page.Title,
		Body:        payload.Page.Body,
		Instruction: payload.Page.Title + "\n\n" + payload.Page.Body,
		Actor:       domain.EventActor{ID: payload.UserAccount, Name: payload.UserName},
		Target: domain.EventTarget{
			Workspace: cfg.SiteURL,
			Project:   payload.Page.SpaceKey,
			ItemID:    payload.Page.ID,
			URL:       payload.Page.Self,
		},
		Raw: body,
	}}, nil
}

func decodeConfig(raw json.RawMessage) (atlassian.Config, error) {
	var in struct {
		MCPURL              *json.RawMessage `json:"mcp_url"`
		SiteURL             string           `json:"site_url"`
		SpaceKey            string           `json:"space_key"`
		PollIntervalSeconds int              `json:"poll_interval_seconds"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return atlassian.Config{}, err
	}
	if in.MCPURL != nil {
		return atlassian.Config{}, errors.New("mcp_url is service configuration and cannot be set per instance")
	}
	return atlassian.Config{
		SiteURL:             strings.TrimRight(strings.TrimSpace(in.SiteURL), "/"),
		ScopeKey:            strings.TrimSpace(in.SpaceKey),
		PollIntervalSeconds: in.PollIntervalSeconds,
	}, nil
}
