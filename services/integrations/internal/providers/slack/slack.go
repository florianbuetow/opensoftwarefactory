// Package slack implements the Slack connector using upstream MCP proxying, Socket Mode WS streaming, and Events API webhooks.
package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/intake"
	"opensoftwarefactory/integrations/internal/mcp"
	"opensoftwarefactory/integrations/internal/providers/shared"
	"opensoftwarefactory/integrations/internal/transport"
)

const (
	eventMention       = "mention"
	eventMessage       = "message"
	eventReactionAdded = "reaction_added"
)

// Config holds non-secret per-instance settings for Slack.
type Config struct {
	Workspace     string `json:"workspace"`
	Channels      string `json:"channels,omitempty"`
	APIURL        string `json:"api_url,omitempty"`
	MCPURL        string `json:"mcp_url,omitempty"`
	SocketModeURL string `json:"socket_mode_url,omitempty"`
}

// Provider implements Slack MCP proxying, Socket Mode ingestion, and Events API webhook parsing.
type Provider struct {
	tc            *transport.Client
	now           func() time.Time
	defaultAPIURL string
	defaultMCPURL string
	mentionHandle string
	webhookSkew   time.Duration
}

// New constructs a Slack provider configured from integrations YAML settings.
func New(tc *transport.Client, defaultAPIURL, defaultMCPURL, mentionHandle string, webhookSkew time.Duration) *Provider {
	return &Provider{
		tc:            tc,
		defaultAPIURL: strings.TrimRight(strings.TrimSpace(defaultAPIURL), "/"),
		defaultMCPURL: strings.TrimRight(strings.TrimSpace(defaultMCPURL), "/"),
		mentionHandle: strings.TrimSpace(mentionHandle),
		webhookSkew:   webhookSkew,
		now:           time.Now,
	}
}

// Kind returns the canonical connector identifier.
func (p *Provider) Kind() string { return "slack" }

// Metadata advertises Slack UI schema, intake event types, and recommended MCP gateway tool rules.
func (p *Provider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{
		Kind:        p.Kind(),
		DisplayName: "Slack",
		Mode:        "proxy",
		Description: "Upstream Slack MCP server with Socket Mode websocket streaming and Events API webhooks",
		EventTypes:  []string{eventMention, eventMessage, eventReactionAdded},
		Allowlist:   []string{"slack_send_message", "slack_read_channel", "slack_read_thread", "slack_search_messages", "slack_list_channels"},
		Denylist:    []string{"slack_delete_*"},
		ConfigFields: []domain.FieldSpec{
			{Name: "workspace", Label: "Workspace name", Type: "text", Placeholder: "acme-slack", Tip: "Slack workspace slug or friendly identifier", Required: true},
			{Name: "channels", Label: "Channel IDs", Type: "text", Placeholder: "C01234567, C09876543", Tip: "Optional comma-separated Slack channel IDs limiting intake events"},
		},
		SecretFields: []domain.FieldSpec{
			{Name: "bot_token", Label: "Bot user OAuth token", Type: "password", Tip: "Slack xoxb token with chat:write and channel history scopes", Required: true, Secret: true},
			{Name: "app_token", Label: "App-level Socket Mode token", Type: "password", Tip: "Slack xapp token with connections:write for cluster-inbound Socket Mode", Secret: true},
			{Name: "signing_secret", Label: "Webhook signing secret", Type: "password", Tip: "Optional Slack signing secret for verifying HTTP Events API callbacks", Secret: true},
		},
	}
}

// ValidateConfig validates Slack configuration JSON and required credentials.
func (p *Provider) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	if strings.TrimSpace(auth["bot_token"]) == "" {
		return nil, errors.New("bot_token secret is required")
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, errors.New("config must be valid JSON")
	}
	cfg.Workspace = strings.TrimSpace(cfg.Workspace)
	if cfg.Workspace == "" {
		return nil, errors.New("workspace is required")
	}
	cfg.Channels = strings.TrimSpace(cfg.Channels)
	if strings.TrimSpace(cfg.APIURL) != "" {
		u, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
		if err != nil {
			return nil, fmt.Errorf("api_url: %w", err)
		}
		cfg.APIURL = u
	}
	if strings.TrimSpace(cfg.MCPURL) != "" {
		u, err := shared.ResolveHTTPURL(cfg.MCPURL, p.defaultMCPURL)
		if err != nil {
			return nil, fmt.Errorf("mcp_url: %w", err)
		}
		cfg.MCPURL = u
	}
	return json.Marshal(cfg)
}

// MCPTarget directs mcp-gateway traffic to upstream Slack MCP with bot_token injection.
func (p *Provider) MCPTarget(ctx context.Context, raw json.RawMessage, auth domain.AuthProvider) (domain.MCPUpstream, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return domain.MCPUpstream{}, err
	}
	mat, err := auth.Material(ctx)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	token := strings.TrimSpace(mat["bot_token"])
	if token == "" {
		return domain.MCPUpstream{}, errors.New("bot_token secret is missing")
	}
	mcpURL, err := shared.ResolveHTTPURL(cfg.MCPURL, p.defaultMCPURL)
	if err != nil {
		return domain.MCPUpstream{}, err
	}
	return domain.MCPUpstream{
		URL:     mcpURL,
		Headers: map[string]string{"Authorization": "Bearer " + token},
		Secrets: mat.Secrets(),
	}, nil
}

// TestConnection verifies Slack auth.test and probes upstream MCP tools/list.
func (p *Provider) TestConnection(ctx context.Context, raw json.RawMessage, auth domain.AuthMaterial) (domain.ProbeResult, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return domain.ProbeResult{}, err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	botTok := strings.TrimSpace(auth["bot_token"])
	authInfo, err := p.authTest(ctx, apiURL, botTok, auth.Secrets()...)
	if err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	mcpURL, err := shared.ResolveHTTPURL(cfg.MCPURL, p.defaultMCPURL)
	if err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	tools, err := mcp.ProbeUpstream(ctx, p.tc, domain.MCPUpstream{
		URL:     mcpURL,
		Headers: map[string]string{"Authorization": "Bearer " + botTok},
		Secrets: auth.Secrets(),
	})
	if err != nil {
		return domain.ProbeResult{OK: false, BotID: authInfo.BotID, Identity: authInfo.User, Detail: err.Error()}, err
	}
	return domain.ProbeResult{
		OK:       true,
		BotID:    authInfo.BotID,
		Identity: authInfo.Team + " / " + authInfo.User,
		Detail:   fmt.Sprintf("Authenticated in %s as %s (%d MCP tools)", authInfo.Team, authInfo.User, len(tools)),
	}, nil
}

// RunStream opens a Slack Socket Mode WebSocket connection, acknowledges frames immediately, and emits normalized events.
func (p *Provider) RunStream(ctx context.Context, inst *domain.Instance, auth domain.AuthProvider, emit func(context.Context, *domain.NormalizedEvent) error) error {
	var cfg Config
	if err := json.Unmarshal(inst.Config, &cfg); err != nil {
		return err
	}
	mat, err := auth.Material(ctx)
	if err != nil {
		return err
	}
	appTok := strings.TrimSpace(mat["app_token"])
	botTok := strings.TrimSpace(mat["bot_token"])
	if appTok == "" {
		<-ctx.Done()
		return nil
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return err
	}
	authInfo, err := p.authTest(ctx, apiURL, botTok, mat.Secrets()...)
	if err != nil {
		return err
	}

	wsURL := strings.TrimSpace(cfg.SocketModeURL)
	if wsURL == "" {
		var openResp struct {
			URL   string `json:"url"`
			Error string `json:"error"`
			OK    bool   `json:"ok"`
		}
		if _, openErr := p.tc.DoJSON(ctx, http.MethodPost, apiURL+"/apps.connections.open", map[string]string{
			"Authorization": "Bearer " + appTok,
		}, map[string]any{}, &openResp, mat.Secrets()...); openErr != nil {
			return openErr
		}
		if !openResp.OK || openResp.URL == "" {
			return fmt.Errorf("apps.connections.open failed: %s", openResp.Error)
		}
		wsURL = openResp.URL
	}

	conn, wsResp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: p.tc.HTTPClient()})
	if wsResp != nil && wsResp.Body != nil {
		if closeErr := wsResp.Body.Close(); closeErr != nil {
			return closeErr
		}
	}
	if err != nil {
		return fmt.Errorf("connecting to Slack Socket Mode: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(websocket.StatusNormalClosure, "bye"); closeErr != nil {
			return
		}
	}()

	for {
		var frame struct {
			EnvelopeID string          `json:"envelope_id"`
			Type       string          `json:"type"`
			Payload    json.RawMessage `json:"payload"`
		}
		if readErr := wsjson.Read(ctx, conn, &frame); readErr != nil {
			return readErr
		}
		if frame.EnvelopeID != "" {
			if ackErr := wsjson.Write(ctx, conn, map[string]string{"envelope_id": frame.EnvelopeID}); ackErr != nil {
				return ackErr
			}
		}
		if frame.Type == "disconnect" {
			return nil
		}
		if frame.Type != "events_api" || len(frame.Payload) == 0 {
			continue
		}
		events, parseErr := p.normalizeCallback(inst, &cfg, &authInfo, frame.Payload)
		if parseErr != nil {
			continue
		}
		for _, ev := range events {
			if emitErr := emit(ctx, ev); emitErr != nil {
				return emitErr
			}
		}
	}
}

// ParseWebhook verifies X-Slack-Signature (v0 HMAC-SHA256) and timestamp skew, then normalizes event_callback payloads.
func (p *Provider) ParseWebhook(_ context.Context, inst *domain.Instance, auth domain.AuthMaterial, headers map[string]string, body []byte) ([]*domain.NormalizedEvent, error) {
	if secret := strings.TrimSpace(auth["signing_secret"]); secret != "" {
		tsRaw := strings.TrimSpace(headers["x-slack-request-timestamp"])
		tsSec, err := strconv.ParseInt(tsRaw, 10, 64)
		if err != nil {
			return nil, errors.New("invalid X-Slack-Request-Timestamp header")
		}
		delta := p.now().UTC().Sub(time.Unix(tsSec, 0))
		if delta < -p.webhookSkew || delta > p.webhookSkew {
			return nil, errors.New("stale Slack request timestamp")
		}
		base := []byte("v0:" + tsRaw + ":" + string(body))
		if !shared.VerifyHMACSHA256Hex(secret, base, headers["x-slack-signature"]) {
			return nil, errors.New("invalid X-Slack-Signature header")
		}
	}
	var cfg Config
	if err := json.Unmarshal(inst.Config, &cfg); err != nil {
		return nil, err
	}
	return p.normalizeCallback(inst, &cfg, &authTestResponse{}, body)
}

type authTestResponse struct {
	Team   string `json:"team"`
	User   string `json:"user"`
	UserID string `json:"user_id"`
	BotID  string `json:"bot_id"`
	Error  string `json:"error"`
	OK     bool   `json:"ok"`
}

func (p *Provider) authTest(ctx context.Context, apiURL, botToken string, secrets ...string) (authTestResponse, error) {
	var resp authTestResponse
	if _, err := p.tc.DoJSON(ctx, http.MethodPost, apiURL+"/auth.test", map[string]string{
		"Authorization": "Bearer " + botToken,
	}, map[string]any{}, &resp, secrets...); err != nil {
		return authTestResponse{}, err
	}
	if !resp.OK {
		return authTestResponse{}, fmt.Errorf("slack auth.test failed: %s", resp.Error)
	}
	return resp, nil
}

func (p *Provider) normalizeCallback(inst *domain.Instance, cfg *Config, self *authTestResponse, raw []byte) ([]*domain.NormalizedEvent, error) {
	var envelope struct {
		Type    string `json:"type"`
		EventID string `json:"event_id"`
		TeamID  string `json:"team_id"`
		Event   struct {
			Type     string `json:"type"`
			Subtype  string `json:"subtype"`
			User     string `json:"user"`
			BotID    string `json:"bot_id"`
			Channel  string `json:"channel"`
			Text     string `json:"text"`
			TS       string `json:"ts"`
			ThreadTS string `json:"thread_ts"`
			Reaction string `json:"reaction"`
		} `json:"event"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if envelope.Type != "event_callback" {
		return nil, nil
	}
	if cfg.Channels != "" && envelope.Event.Channel != "" {
		allowed := false
		for _, ch := range strings.Split(cfg.Channels, ",") {
			if strings.TrimSpace(ch) == envelope.Event.Channel {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, nil
		}
	}
	evType := envelope.Event.Type
	switch evType {
	case "app_mention":
		evType = eventMention
	case eventMessage:
		if shared.ContainsMention(envelope.Event.Text, p.mentionHandle) {
			evType = eventMention
		}
	case eventReactionAdded:
		evType = eventReactionAdded
	}
	isBot := envelope.Event.BotID != "" ||
		envelope.Event.Subtype == "bot_message" ||
		(self.UserID != "" && envelope.Event.User == self.UserID) ||
		(self.BotID != "" && envelope.Event.BotID == self.BotID)

	thread := envelope.Event.ThreadTS
	if thread == "" {
		thread = envelope.Event.TS
	}
	id := envelope.EventID
	if id == "" {
		id = intake.DeterministicEventID(p.Kind(), inst.ID, envelope.Event.Channel, envelope.Event.TS, evType)
	}
	text := envelope.Event.Text
	if text == "" && envelope.Event.Reaction != "" {
		text = "reaction:" + envelope.Event.Reaction
	}
	return []*domain.NormalizedEvent{{
		EventID:     id,
		Kind:        p.Kind(),
		InstanceID:  inst.ID,
		EventType:   evType,
		OccurredAt:  p.now().UTC(),
		Body:        text,
		Instruction: text,
		Actor: domain.EventActor{
			ID:    envelope.Event.User,
			IsBot: isBot,
		},
		Target: domain.EventTarget{
			Workspace: cfg.Workspace,
			Project:   envelope.TeamID,
			Channel:   envelope.Event.Channel,
			ThreadID:  thread,
			ItemID:    envelope.Event.TS,
		},
		Raw: raw,
	}}, nil
}
