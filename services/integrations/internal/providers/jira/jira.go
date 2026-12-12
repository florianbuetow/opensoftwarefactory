// Package jira implements the Jira connector via official Atlassian MCP, JQL polling, and webhooks.
package jira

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
	providerKind        = "jira"
	eventIssueCreated   = "issue.created"
	eventIssueUpdated   = "issue.updated"
	eventCommentCreated = "comment.created"
	eventMention        = "mention"
)

// Provider implements the Jira connector instance lifecycle, proxy MCP target, JQL poller, and webhooks.
type Provider struct {
	tc              *transport.Client
	atlassianMCPURL string
	mentionHandle   string
	defaultPoll     int
}

// New constructs a Jira provider configured from integrations YAML settings.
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

// Metadata advertises Jira UI schema, event types, and recommended MCP gateway tool rules.
func (p *Provider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{
		Kind:        p.Kind(),
		DisplayName: "Jira",
		Mode:        "proxy",
		Description: "Official Atlassian MCP for Jira Cloud with JQL delta polling and webhooks",
		EventTypes:  []string{eventIssueCreated, eventIssueUpdated, eventCommentCreated, eventMention},
		Allowlist:   []string{"searchJiraIssuesUsingJql", "getJiraIssue", "addOrEditJiraIssueComment", "transitionJiraIssue", "createJiraIssue", "editJiraIssue"},
		Denylist:    []string{"deleteJiraIssue", "deleteJiraComment", "deleteJiraIssueAttachment"},
		ConfigFields: []domain.FieldSpec{
			{Name: "site_url", Label: "Jira site URL", Type: "url", Placeholder: "https://acme.atlassian.net", Tip: "Base URL of this Jira Cloud or Data Center site", Required: true},
			{Name: "project_key", Label: "Project key", Type: "text", Placeholder: "PLAT", Tip: "Optional Jira project key filtering polled issues"},
			{Name: "poll_interval_seconds", Label: "Poll interval", Type: "minutes", Placeholder: "5", Tip: "How often this connector queries JQL for changed issues"},
		},
		SecretFields: []domain.FieldSpec{
			{Name: "api_key", Label: "Atlassian service account API key", Type: "password", Tip: "Optional service account API key for official Atlassian MCP", Secret: true},
			{Name: "email", Label: "Atlassian account email", Type: "text", Tip: "Email paired with an Atlassian API token for Basic auth", Secret: true},
			{Name: "api_token", Label: "Atlassian API token", Type: "password", Tip: "Atlassian Cloud API token scoped to Jira projects", Secret: true},
			{Name: "pat", Label: "Data Center PAT", Type: "password", Tip: "Optional Jira Data Center personal access token used instead of email and API token", Secret: true},
			{Name: "webhook_secret", Label: "Webhook secret", Type: "password", Tip: "Optional HMAC-SHA256 secret configured on the Jira webhook", Secret: true},
		},
	}
}

// ValidateConfig validates Jira configuration JSON and authentication secrets.
func (p *Provider) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	var parsed struct {
		ProjectKey string `json:"project_key"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, errors.New("config must be valid JSON")
	}
	cfg, err := atlassian.Validate(raw, auth, p.defaultPoll, "project_key", parsed.ProjectKey)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		SiteURL             string `json:"site_url"`
		ProjectKey          string `json:"project_key,omitempty"`
		PollIntervalSeconds int    `json:"poll_interval_seconds"`
	}{
		SiteURL:             cfg.SiteURL,
		ProjectKey:          cfg.ScopeKey,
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

// TestConnection verifies /rest/api/3/myself against Jira and probes upstream MCP tools/list.
func (p *Provider) TestConnection(ctx context.Context, raw json.RawMessage, auth domain.AuthMaterial) (domain.ProbeResult, error) {
	cfg, err := decodeConfig(raw)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	header, err := atlassian.AuthHeader(auth)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	var myself struct {
		AccountID   string `json:"accountId"`
		DisplayName string `json:"displayName"`
	}
	if _, doErr := p.tc.DoJSON(ctx, http.MethodGet, cfg.SiteURL+"/rest/api/3/myself", map[string]string{
		"Authorization": header,
		"Accept":        "application/json",
	}, nil, &myself, auth.Secrets()...); doErr != nil {
		return domain.ProbeResult{OK: false, Detail: doErr.Error()}, doErr
	}
	upstream, err := atlassian.BuildMCPUpstream(auth, p.atlassianMCPURL)
	if err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	tools, err := mcp.ProbeUpstream(ctx, p.tc, upstream)
	if err != nil {
		return domain.ProbeResult{OK: false, BotID: myself.AccountID, Identity: myself.DisplayName, Detail: err.Error()}, err
	}
	return domain.ProbeResult{
		OK:       true,
		BotID:    myself.AccountID,
		Identity: myself.DisplayName,
		Detail:   fmt.Sprintf("Authenticated as %s (%d MCP tools)", myself.DisplayName, len(tools)),
	}, nil
}

// Poll runs an incremental JQL search from cursor and emits normalized Jira events.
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

	var myself struct {
		AccountID string `json:"accountId"`
	}
	if _, myselfErr := p.tc.DoJSON(ctx, http.MethodGet, cfg.SiteURL+"/rest/api/3/myself", headers, nil, &myself, mat.Secrets()...); myselfErr != nil {
		return nil, cursor, myselfErr
	}

	since := cursor.Cursor
	if since.IsZero() {
		since = time.Now().UTC().Add(-10 * time.Minute)
	}
	jql := fmt.Sprintf(`updated >= %q`, since.UTC().Format("2006-01-02 15:04"))
	if cfg.ScopeKey != "" {
		jql = fmt.Sprintf(`project = %q AND %s`, cfg.ScopeKey, jql)
	}
	jql += " ORDER BY updated ASC"

	var searchResp struct {
		Issues []struct {
			ID     string `json:"id"`
			Key    string `json:"key"`
			Self   string `json:"self"`
			Fields struct {
				Description any `json:"description"`
				Creator     *struct {
					AccountID   string `json:"accountId"`
					DisplayName string `json:"displayName"`
				} `json:"creator"`
				Summary string `json:"summary"`
				Created string `json:"created"`
				Updated string `json:"updated"`
				Project struct {
					Key string `json:"key"`
				} `json:"project"`
				Status struct {
					Name string `json:"name"`
				} `json:"status"`
				Labels []string `json:"labels"`
			} `json:"fields"`
		} `json:"issues"`
	}
	searchURL := cfg.SiteURL + "/rest/api/3/search/jql?maxResults=50&fields=summary,description,created,updated,labels,project,status,creator&jql=" + url.QueryEscape(jql)
	if _, doErr := p.tc.DoJSON(ctx, http.MethodGet, searchURL, headers, nil, &searchResp, mat.Secrets()...); doErr != nil {
		return nil, cursor, doErr
	}

	maxTS := since
	events := make([]*domain.NormalizedEvent, 0, len(searchResp.Issues))
	for i := range searchResp.Issues {
		issue := &searchResp.Issues[i]
		updatedAt := shared.ParseTimestamp(issue.Fields.Updated, since)
		createdAt := shared.ParseTimestamp(issue.Fields.Created, updatedAt)
		if !updatedAt.After(since) && cursor.LastID != "" && issue.Key <= cursor.LastID {
			continue
		}
		if updatedAt.After(maxTS) {
			maxTS = updatedAt
			cursor.LastID = issue.Key
		}
		evType := eventIssueUpdated
		if createdAt.After(since) {
			evType = eventIssueCreated
		}
		desc := atlassian.ExtractPlainText(issue.Fields.Description)
		if shared.ContainsMention(issue.Fields.Summary+"\n"+desc, p.mentionHandle) {
			evType = eventMention
		}
		actor := domain.EventActor{}
		if issue.Fields.Creator != nil {
			actor.ID = issue.Fields.Creator.AccountID
			actor.Name = issue.Fields.Creator.DisplayName
			actor.IsBot = myself.AccountID != "" && issue.Fields.Creator.AccountID == myself.AccountID
		}
		raw, marshalErr := json.Marshal(issue)
		if marshalErr != nil {
			return nil, cursor, marshalErr
		}
		events = append(events, &domain.NormalizedEvent{
			EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, issue.ID, issue.Fields.Updated, evType),
			Kind:        p.Kind(),
			InstanceID:  inst.ID,
			EventType:   evType,
			OccurredAt:  updatedAt,
			Title:       issue.Key + ": " + issue.Fields.Summary,
			Body:        desc,
			Instruction: issue.Fields.Summary + "\n\n" + desc,
			State:       issue.Fields.Status.Name,
			Actor:       actor,
			Target: domain.EventTarget{
				Workspace: cfg.SiteURL,
				Project:   issue.Fields.Project.Key,
				ItemID:    issue.Key,
				URL:       cfg.SiteURL + "/browse/" + issue.Key,
			},
			Labels: issue.Fields.Labels,
			Raw:    raw,
		})
	}
	cursor.Cursor = maxTS
	return events, cursor, nil
}

// ParseWebhook validates Jira HMAC signatures when configured and normalizes Jira issue/comment webhooks.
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
		User *struct {
			AccountID   string `json:"accountId"`
			DisplayName string `json:"displayName"`
		} `json:"user"`
		Issue *struct {
			ID     string `json:"id"`
			Key    string `json:"key"`
			Fields struct {
				Description any    `json:"description"`
				Summary     string `json:"summary"`
				Project     struct {
					Key string `json:"key"`
				} `json:"project"`
				Status struct {
					Name string `json:"name"`
				} `json:"status"`
				Labels []string `json:"labels"`
			} `json:"fields"`
		} `json:"issue"`
		Comment *struct {
			Body any    `json:"body"`
			ID   string `json:"id"`
		} `json:"comment"`
		WebhookEvent string `json:"webhookEvent"`
		Timestamp    int64  `json:"timestamp"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("invalid Jira webhook JSON: %w", err)
	}
	if payload.Issue == nil {
		return nil, nil
	}
	evType := eventIssueUpdated
	switch payload.WebhookEvent {
	case "jira:issue_created":
		evType = eventIssueCreated
	case "comment_created":
		evType = eventCommentCreated
	}
	bodyText := atlassian.ExtractPlainText(payload.Issue.Fields.Description)
	if payload.Comment != nil {
		bodyText = atlassian.ExtractPlainText(payload.Comment.Body)
	}
	if shared.ContainsMention(payload.Issue.Fields.Summary+"\n"+bodyText, p.mentionHandle) {
		evType = eventMention
	}
	if cfg.ScopeKey != "" && payload.Issue.Fields.Project.Key != "" && !strings.EqualFold(cfg.ScopeKey, payload.Issue.Fields.Project.Key) {
		return nil, nil
	}
	actor := domain.EventActor{}
	if payload.User != nil {
		actor.ID = payload.User.AccountID
		actor.Name = payload.User.DisplayName
	}
	occurred := time.Now().UTC()
	if payload.Timestamp > 0 {
		occurred = time.UnixMilli(payload.Timestamp).UTC()
	}
	return []*domain.NormalizedEvent{{
		EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, payload.Issue.ID, fmt.Sprintf("%d", payload.Timestamp), evType),
		Kind:        p.Kind(),
		InstanceID:  inst.ID,
		EventType:   evType,
		OccurredAt:  occurred,
		Title:       payload.Issue.Key + ": " + payload.Issue.Fields.Summary,
		Body:        bodyText,
		Instruction: payload.Issue.Fields.Summary + "\n\n" + bodyText,
		State:       payload.Issue.Fields.Status.Name,
		Actor:       actor,
		Target: domain.EventTarget{
			Workspace: cfg.SiteURL,
			Project:   payload.Issue.Fields.Project.Key,
			ItemID:    payload.Issue.Key,
			URL:       cfg.SiteURL + "/browse/" + payload.Issue.Key,
		},
		Labels: payload.Issue.Fields.Labels,
		Raw:    body,
	}}, nil
}

func decodeConfig(raw json.RawMessage) (atlassian.Config, error) {
	var in struct {
		MCPURL              *json.RawMessage `json:"mcp_url"`
		SiteURL             string           `json:"site_url"`
		ProjectKey          string           `json:"project_key"`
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
		ScopeKey:            strings.TrimSpace(in.ProjectKey),
		PollIntervalSeconds: in.PollIntervalSeconds,
	}, nil
}
