// Package linear implements the Linear connector using upstream MCP proxying, GraphQL polling, and webhooks.
package linear

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/intake"
	"opensoftwarefactory/integrations/internal/mcp"
	"opensoftwarefactory/integrations/internal/providers/shared"
	"opensoftwarefactory/integrations/internal/transport"
)

// Config holds non-secret per-instance settings for Linear.
type Config struct {
	Workspace           string `json:"workspace"`
	TeamKey             string `json:"team_key,omitempty"`
	APIURL              string `json:"api_url,omitempty"`
	PollIntervalSeconds int    `json:"poll_interval_seconds"`
}

const (
	eventIssueCreated   = "issue.created"
	eventIssueUpdated   = "issue.updated"
	eventCommentCreated = "comment.created"
	eventMention        = "mention"
)

// Provider implements Linear upstream MCP proxying, GraphQL delta polling, and webhook ingestion.
type Provider struct {
	tc            *transport.Client
	defaultAPIURL string
	defaultMCPURL string
	mentionHandle string
	defaultPoll   int
}

// New constructs a Linear provider configured from integrations YAML settings.
func New(tc *transport.Client, defaultAPIURL, defaultMCPURL, mentionHandle string, defaultPollSeconds int) *Provider {
	return &Provider{
		tc:            tc,
		defaultAPIURL: strings.TrimRight(strings.TrimSpace(defaultAPIURL), "/"),
		defaultMCPURL: strings.TrimRight(strings.TrimSpace(defaultMCPURL), "/"),
		mentionHandle: strings.TrimSpace(mentionHandle),
		defaultPoll:   defaultPollSeconds,
	}
}

// Kind returns the canonical connector identifier.
func (p *Provider) Kind() string { return "linear" }

// Metadata advertises Linear UI schema, intake event types, and recommended MCP gateway rules.
func (p *Provider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{
		Kind:        p.Kind(),
		DisplayName: "Linear",
		Mode:        "proxy",
		Description: "Official Linear MCP server with GraphQL delta polling and webhook intake",
		EventTypes:  []string{eventIssueCreated, eventIssueUpdated, eventCommentCreated, eventMention},
		Allowlist:   []string{"list_issues", "get_issue", "list_comments", "save_comment", "save_issue", "search_documentation"},
		Denylist:    []string{"delete_*"},
		ConfigFields: []domain.FieldSpec{
			{Name: "workspace", Label: "Workspace", Type: "text", Placeholder: "eng-workspace", Tip: "Linear workspace slug shown in issue URLs", Required: true},
			{Name: "team_key", Label: "Team key", Type: "text", Placeholder: "ENG", Tip: "Optional Linear team key limiting polled issues and events"},
			{Name: "poll_interval_seconds", Label: "Poll interval", Type: "minutes", Placeholder: "5", Tip: "How often this connector polls Linear for updated issues and comments"},
		},
		SecretFields: []domain.FieldSpec{
			{Name: "api_key", Label: "API key or OAuth token", Type: "password", Tip: "Linear personal API key or workspace OAuth bearer token", Required: true, Secret: true},
			{Name: "webhook_secret", Label: "Webhook signing secret", Type: "password", Tip: "Optional Linear webhook HMAC-SHA256 signing secret", Secret: true},
		},
	}
}

// ValidateConfig validates non-secret JSON configuration and required credentials.
func (p *Provider) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	if strings.TrimSpace(auth["api_key"]) == "" {
		return nil, errors.New("api_key secret is required")
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, errors.New("config must be valid JSON")
	}
	cfg.Workspace = strings.TrimSpace(cfg.Workspace)
	cfg.TeamKey = strings.TrimSpace(cfg.TeamKey)
	if cfg.Workspace == "" {
		return nil, errors.New("workspace is required")
	}
	if cfg.PollIntervalSeconds <= 0 {
		cfg.PollIntervalSeconds = p.defaultPoll
	}
	if cfg.PollIntervalSeconds <= 0 {
		return nil, errors.New("poll_interval_seconds must be positive")
	}
	if strings.TrimSpace(cfg.APIURL) != "" {
		u, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
		if err != nil {
			return nil, fmt.Errorf("api_url: %w", err)
		}
		cfg.APIURL = u
	}
	if err := rejectMCPOverride(raw); err != nil {
		return nil, err
	}
	return json.Marshal(cfg)
}

// MCPTarget returns the upstream Linear streamable-http MCP endpoint and Bearer authorization header.
func (p *Provider) MCPTarget(_ context.Context, raw json.RawMessage, auth domain.AuthProvider) (domain.MCPUpstream, error) {
	if err := rejectMCPOverride(raw); err != nil {
		return domain.MCPUpstream{}, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return domain.MCPUpstream{}, err
	}
	mat, err := auth.Material(context.Background())
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	token := strings.TrimSpace(mat["api_key"])
	if token == "" {
		return domain.MCPUpstream{}, errors.New("api_key secret is missing")
	}
	url, err := shared.ResolveHTTPURL("", p.defaultMCPURL)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	return domain.MCPUpstream{
		URL:     url,
		Headers: map[string]string{"Authorization": "Bearer " + token},
		Secrets: mat.Secrets(),
	}, nil
}

// TestConnection verifies Linear GraphQL viewer auth and probes upstream MCP tools/list.
func (p *Provider) TestConnection(ctx context.Context, raw json.RawMessage, auth domain.AuthMaterial) (domain.ProbeResult, error) {
	if err := rejectMCPOverride(raw); err != nil {
		return domain.ProbeResult{}, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return domain.ProbeResult{}, err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	token := strings.TrimSpace(auth["api_key"])
	var viewerResp struct {
		Viewer struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"viewer"`
	}
	if doErr := p.tc.DoGraphQL(ctx, apiURL, authHeaders(token), `query { viewer { id name email } }`, nil, &viewerResp, auth.Secrets()...); doErr != nil {
		return domain.ProbeResult{OK: false, Detail: doErr.Error()}, doErr
	}
	mcpURL, err := shared.ResolveHTTPURL("", p.defaultMCPURL)
	if err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	upstream := domain.MCPUpstream{URL: mcpURL, Headers: map[string]string{"Authorization": "Bearer " + token}, Secrets: auth.Secrets()}
	tools, err := mcp.ProbeUpstream(ctx, p.tc, upstream)
	if err != nil {
		return domain.ProbeResult{OK: false, BotID: viewerResp.Viewer.ID, Identity: viewerResp.Viewer.Name, Detail: err.Error()}, err
	}
	return domain.ProbeResult{
		OK:       true,
		BotID:    viewerResp.Viewer.ID,
		Identity: viewerResp.Viewer.Name,
		Detail:   fmt.Sprintf("Authenticated as %s (%d MCP tools)", viewerResp.Viewer.Name, len(tools)),
	}, nil
}

func rejectMCPOverride(raw json.RawMessage) error {
	var configured map[string]json.RawMessage
	if err := json.Unmarshal(raw, &configured); err != nil {
		return errors.New("config must be valid JSON")
	}
	if _, overridden := configured["mcp_url"]; overridden {
		return errors.New("mcp_url is service configuration and cannot be set per instance")
	}
	return nil
}

// Poll queries Linear GraphQL for updated issues since cursor and emits normalized events.
func (p *Provider) Poll(ctx context.Context, inst *domain.Instance, auth domain.AuthProvider, cursor *domain.SyncCursor) ([]*domain.NormalizedEvent, *domain.SyncCursor, error) {
	var cfg Config
	if err := json.Unmarshal(inst.Config, &cfg); err != nil {
		return nil, cursor, err
	}
	mat, err := auth.Material(ctx)
	if err != nil {
		return nil, cursor, err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return nil, cursor, err
	}
	headers := authHeaders(strings.TrimSpace(mat["api_key"]))

	// Query authenticated viewer id for self-loop detection.
	var viewerResp struct {
		Viewer struct {
			ID string `json:"id"`
		} `json:"viewer"`
	}
	if viewerErr := p.tc.DoGraphQL(ctx, apiURL, headers, `query { viewer { id } }`, nil, &viewerResp, mat.Secrets()...); viewerErr != nil {
		return nil, cursor, viewerErr
	}
	botID := viewerResp.Viewer.ID

	since := cursor.Cursor
	if since.IsZero() {
		since = time.Now().UTC().Add(-10 * time.Minute)
	}
	var resp struct {
		Issues struct {
			Nodes []struct {
				ID          string `json:"id"`
				Identifier  string `json:"identifier"`
				Title       string `json:"title"`
				Description string `json:"description"`
				URL         string `json:"url"`
				CreatedAt   string `json:"createdAt"`
				UpdatedAt   string `json:"updatedAt"`
				Team        struct {
					Key string `json:"key"`
				} `json:"team"`
				State struct {
					Name string `json:"name"`
				} `json:"state"`
				Creator *struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"creator"`
				Labels struct {
					Nodes []struct {
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"labels"`
			} `json:"nodes"`
		} `json:"issues"`
	}

	const q = `query($after: DateTimeOrDuration!) {
		issues(filter: { updatedAt: { gt: $after } }, first: 50) {
			nodes {
				id identifier title description url createdAt updatedAt
				team { key }
				state { name }
				creator { id name }
				labels { nodes { name } }
			}
		}
	}`
	if err := p.tc.DoGraphQL(ctx, apiURL, headers, q, map[string]any{"after": since.UTC().Format(time.RFC3339)}, &resp, mat.Secrets()...); err != nil {
		return nil, cursor, err
	}

	maxTS := since
	events := make([]*domain.NormalizedEvent, 0, len(resp.Issues.Nodes))
	for i := range resp.Issues.Nodes {
		issue := &resp.Issues.Nodes[i]
		if cfg.TeamKey != "" && !strings.EqualFold(cfg.TeamKey, issue.Team.Key) {
			continue
		}
		updatedAt := shared.ParseTimestamp(issue.UpdatedAt, since)
		createdAt := shared.ParseTimestamp(issue.CreatedAt, updatedAt)
		if updatedAt.After(maxTS) {
			maxTS = updatedAt
		}
		evType := eventIssueUpdated
		if !createdAt.After(since) && createdAt.Equal(updatedAt) {
			evType = eventIssueUpdated
		} else if createdAt.After(since) {
			evType = eventIssueCreated
		}
		if shared.ContainsMention(issue.Title+"\n"+issue.Description, p.mentionHandle) {
			evType = eventMention
		}
		labels := make([]string, 0, len(issue.Labels.Nodes))
		for _, l := range issue.Labels.Nodes {
			labels = append(labels, l.Name)
		}
		actor := domain.EventActor{}
		if issue.Creator != nil {
			actor.ID = issue.Creator.ID
			actor.Name = issue.Creator.Name
			actor.IsBot = botID != "" && issue.Creator.ID == botID
		}
		raw, marshalErr := json.Marshal(issue)
		if marshalErr != nil {
			return nil, cursor, marshalErr
		}
		events = append(events, &domain.NormalizedEvent{
			EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, issue.ID, issue.UpdatedAt, evType),
			Kind:        p.Kind(),
			InstanceID:  inst.ID,
			EventType:   evType,
			OccurredAt:  updatedAt,
			Title:       issue.Identifier + ": " + issue.Title,
			Body:        issue.Description,
			Instruction: issue.Title + "\n\n" + issue.Description,
			State:       issue.State.Name,
			Actor:       actor,
			Target: domain.EventTarget{
				Workspace: cfg.Workspace,
				Project:   issue.Team.Key,
				ItemID:    issue.Identifier,
				URL:       issue.URL,
			},
			Labels: labels,
			Raw:    raw,
		})
	}
	cursor.Cursor = maxTS
	return events, cursor, nil
}

// ParseWebhook validates Linear-Signature HMAC-SHA256 (when configured) and normalizes issue/comment events.
func (p *Provider) ParseWebhook(_ context.Context, inst *domain.Instance, auth domain.AuthMaterial, headers map[string]string, body []byte) ([]*domain.NormalizedEvent, error) {
	if secret := strings.TrimSpace(auth["webhook_secret"]); secret != "" {
		if !shared.VerifyHMACSHA256Hex(secret, body, headers["linear-signature"]) {
			return nil, errors.New("invalid Linear-Signature header")
		}
	}
	var cfg Config
	if len(inst.Config) > 0 {
		if err := json.Unmarshal(inst.Config, &cfg); err != nil {
			return nil, err
		}
	}
	var payload struct {
		Actor     *domain.EventActor `json:"actor"`
		Action    string             `json:"action"`
		Type      string             `json:"type"`
		URL       string             `json:"url"`
		WebhookID string             `json:"webhookId"`
		Data      struct {
			Issue *struct {
				Identifier string `json:"identifier"`
				Title      string `json:"title"`
			} `json:"issue"`
			Team *struct {
				Key string `json:"key"`
			} `json:"team"`
			State *struct {
				Name string `json:"name"`
			} `json:"state"`
			ID          string `json:"id"`
			Identifier  string `json:"identifier"`
			Title       string `json:"title"`
			Body        string `json:"body"`
			Description string `json:"description"`
			URL         string `json:"url"`
			UpdatedAt   string `json:"updatedAt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("invalid Linear webhook JSON: %w", err)
	}
	evType := strings.ToLower(payload.Type) + "." + strings.ToLower(payload.Action) + "d"
	switch payload.Type {
	case "Issue":
		if payload.Action == "create" {
			evType = eventIssueCreated
		} else {
			evType = eventIssueUpdated
		}
	case "Comment":
		evType = eventCommentCreated
	}
	textBody := payload.Data.Body
	if textBody == "" {
		textBody = payload.Data.Description
	}
	title := payload.Data.Title
	itemID := payload.Data.Identifier
	if payload.Data.Issue != nil {
		if title == "" {
			title = payload.Data.Issue.Title
		}
		if itemID == "" {
			itemID = payload.Data.Issue.Identifier
		}
	}
	if shared.ContainsMention(title+"\n"+textBody, p.mentionHandle) {
		evType = eventMention
	}
	var teamKey, stateName string
	if payload.Data.Team != nil {
		teamKey = payload.Data.Team.Key
	}
	if payload.Data.State != nil {
		stateName = payload.Data.State.Name
	}
	if cfg.TeamKey != "" && teamKey != "" && !strings.EqualFold(cfg.TeamKey, teamKey) {
		return nil, nil
	}
	actor := domain.EventActor{}
	if payload.Actor != nil {
		actor = *payload.Actor
	}
	evURL := payload.Data.URL
	if evURL == "" {
		evURL = payload.URL
	}
	return []*domain.NormalizedEvent{{
		EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, payload.WebhookID, payload.Data.ID, payload.Data.UpdatedAt, evType),
		Kind:        p.Kind(),
		InstanceID:  inst.ID,
		EventType:   evType,
		OccurredAt:  shared.ParseTimestamp(payload.Data.UpdatedAt, time.Now().UTC()),
		Title:       title,
		Body:        textBody,
		Instruction: title + "\n\n" + textBody,
		State:       stateName,
		Actor:       actor,
		Target: domain.EventTarget{
			Workspace: cfg.Workspace,
			Project:   teamKey,
			ItemID:    itemID,
			URL:       evURL,
		},
		Raw: body,
	}}, nil
}

func authHeaders(token string) map[string]string {
	if strings.HasPrefix(token, "lin_api_") {
		return map[string]string{"Authorization": token}
	}
	return map[string]string{"Authorization": "Bearer " + token}
}
