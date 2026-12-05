// Package twitch implements a native multi-instance Twitch Chat MCP ToolSet provider with EventSub WebSocket streaming and OAuth refresh.
package twitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/intake"
	"opensoftwarefactory/integrations/internal/providers/shared"
	"opensoftwarefactory/integrations/internal/transport"
)

const (
	eventChatCommand = "chat.command"
	eventChatMention = "chat.mention"
	eventChatMessage = "chat.message"
)

// Config holds non-secret per-instance settings for Twitch Chat.
type Config struct {
	BroadcasterLogin string `json:"broadcaster_login"`
	BroadcasterID    string `json:"broadcaster_id,omitempty"`
	BotLogin         string `json:"bot_login,omitempty"`
	AllowedRoles     string `json:"allowed_roles,omitempty"`
	CommandPrefix    string `json:"command_prefix,omitempty"`
	APIURL           string `json:"api_url,omitempty"`
	TokenURL         string `json:"token_url,omitempty"`
	EventSubURL      string `json:"eventsub_url,omitempty"`
	CooldownSeconds  int    `json:"cooldown_seconds"`
}

// Provider implements native Twitch Helix MCP tools, EventSub WS streaming with role/cooldown gating, and OAuth refresh.
type Provider struct {
	tc                 *transport.Client
	tools              *domain.ToolSet
	now                func() time.Time
	cooldowns          map[string]time.Time
	defaultAPIURL      string
	defaultTokenURL    string
	defaultEventSubURL string
	mentionHandle      string
	cooldownMu         sync.Mutex
	defaultCooldown    int
}

// New constructs a native Twitch provider configured from integrations YAML settings.
func New(tc *transport.Client, defaultAPIURL, defaultTokenURL, defaultEventSubURL, mentionHandle string, defaultCooldownSeconds int) *Provider {
	p := &Provider{
		tc:                 tc,
		defaultAPIURL:      strings.TrimRight(strings.TrimSpace(defaultAPIURL), "/"),
		defaultTokenURL:    strings.TrimRight(strings.TrimSpace(defaultTokenURL), "/"),
		defaultEventSubURL: strings.TrimSpace(defaultEventSubURL),
		defaultCooldown:    defaultCooldownSeconds,
		mentionHandle:      strings.TrimSpace(mentionHandle),
		now:                time.Now,
		cooldowns:          map[string]time.Time{},
	}
	p.tools = domain.NewToolSet(
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "twitch_send_chat_message",
				Description: "Send a chat message to the configured Twitch channel (auto-enforces 500-char limit)",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"},"broadcaster_id":{"type":"string"},"reply_parent_message_id":{"type":"string"}},"required":["message"]}`),
			},
			Handler: p.sendChatMessage,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "twitch_get_chatters",
				Description: "List active chatters in the configured Twitch channel",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"first":{"type":"integer"}}}`),
			},
			Handler: p.getChatters,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "twitch_get_channel_info",
				Description: "Fetch channel title, category, and metadata",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Handler: p.getChannelInfo,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "twitch_update_channel_title",
				Description: "Update the Twitch channel stream title",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]}`),
			},
			Handler: p.updateChannelTitle,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "twitch_get_stream",
				Description: "Check whether the configured Twitch broadcaster is live",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Handler: p.getStream,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "twitch_create_clip",
				Description: "Create a Twitch clip from the currently active live broadcast",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"has_delay":{"type":"boolean"}}}`),
			},
			Handler: p.createClip,
		},
	)
	return p
}

// Kind returns the canonical connector identifier.
func (p *Provider) Kind() string { return "twitch" }

// Metadata advertises Twitch UI schema, intake event types, native MCP tools, and gateway rules.
func (p *Provider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{
		Kind:        p.Kind(),
		DisplayName: "Twitch Chat",
		Mode:        "native",
		Description: "Native Twitch Helix and EventSub WebSocket connector with OAuth auto-refresh and role gating",
		EventTypes:  []string{eventChatCommand, eventChatMention, eventChatMessage},
		Allowlist:   []string{"twitch_send_chat_message", "twitch_get_chatters", "twitch_get_channel_info", "twitch_get_stream"},
		Denylist:    []string{"twitch_update_channel_title", "twitch_create_clip"},
		ConfigFields: []domain.FieldSpec{
			{Name: "broadcaster_login", Label: "Channel login", Type: "text", Placeholder: "streamer_name", Tip: "Twitch channel login name monitored for chat events", Required: true},
			{Name: "broadcaster_id", Label: "Broadcaster user ID", Type: "text", Placeholder: "141981764", Tip: "Optional numeric Twitch user ID resolved automatically during connection test"},
			{Name: "command_prefix", Label: "Command prefix", Type: "text", Placeholder: "!factory", Tip: "Optional chat prefix required for chat.command events"},
			{Name: "allowed_roles", Label: "Allowed chatter roles", Type: "text", Placeholder: "broadcaster, moderator", Tip: "Optional comma-separated roles (broadcaster, moderator, vip, subscriber) gated before intake"},
			{Name: "cooldown_seconds", Label: "Per-user cooldown", Type: "minutes", Placeholder: "1", Tip: "Minimum pause per chatter before forwarding another intake trigger"},
		},
		SecretFields: []domain.FieldSpec{
			{Name: "client_id", Label: "Twitch Client ID", Type: "text", Tip: "Twitch developer application Client-Id sent on Helix requests", Required: true, Secret: true},
			{Name: "client_secret", Label: "Twitch Client Secret", Type: "password", Tip: "Twitch application secret enabling automatic 4-hour OAuth token refresh", Secret: true},
			{Name: "access_token", Label: "Bot OAuth access token", Type: "password", Tip: "User access token with user:read:chat, user:write:chat, and user:bot scopes", Required: true, Secret: true},
			{Name: "refresh_token", Label: "Bot OAuth refresh token", Type: "password", Tip: "OAuth refresh token exchanged before the 4-hour Twitch token expires", Secret: true},
			{Name: "expires_at", Label: "Token expiry (RFC3339)", Type: "text", Tip: "Optional initial expiry timestamp guiding proactive OAuth refresh", Secret: true},
		},
	}
}

// ValidateConfig validates Twitch configuration JSON and OAuth client/token credentials.
func (p *Provider) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	if strings.TrimSpace(auth["client_id"]) == "" || strings.TrimSpace(auth["access_token"]) == "" {
		return nil, errors.New("client_id and access_token secrets are required")
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, errors.New("config must be valid JSON")
	}
	cfg.BroadcasterLogin = strings.ToLower(strings.TrimSpace(cfg.BroadcasterLogin))
	cfg.BroadcasterID = strings.TrimSpace(cfg.BroadcasterID)
	cfg.BotLogin = strings.ToLower(strings.TrimSpace(cfg.BotLogin))
	cfg.AllowedRoles = strings.TrimSpace(cfg.AllowedRoles)
	cfg.CommandPrefix = strings.TrimSpace(cfg.CommandPrefix)
	if cfg.BroadcasterLogin == "" {
		return nil, errors.New("broadcaster_login is required")
	}
	if cfg.CooldownSeconds <= 0 {
		cfg.CooldownSeconds = p.defaultCooldown
	}
	if cfg.CooldownSeconds <= 0 {
		return nil, errors.New("cooldown_seconds must be positive")
	}
	if strings.TrimSpace(cfg.APIURL) != "" {
		u, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
		if err != nil {
			return nil, fmt.Errorf("api_url: %w", err)
		}
		cfg.APIURL = u
	}
	if strings.TrimSpace(cfg.TokenURL) != "" {
		u, err := shared.ResolveHTTPURL(cfg.TokenURL, p.defaultTokenURL)
		if err != nil {
			return nil, fmt.Errorf("token_url: %w", err)
		}
		cfg.TokenURL = u
	}
	if strings.TrimSpace(cfg.EventSubURL) != "" {
		u, err := url.ParseRequestURI(strings.TrimSpace(cfg.EventSubURL))
		if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") {
			return nil, errors.New("eventsub_url must be a ws or wss URL")
		}
		cfg.EventSubURL = u.String()
	}
	return json.Marshal(cfg)
}

// RefreshOAuth refreshes Twitch 4h user access tokens using grant_type=refresh_token.
func (p *Provider) RefreshOAuth(ctx context.Context, current domain.AuthMaterial) (domain.AuthMaterial, error) {
	return p.RefreshOAuthWithURL(ctx, p.defaultTokenURL, current)
}

// RefreshOAuthWithURL refreshes a Twitch OAuth token against tokenURL (allowing per-test URL overrides).
func (p *Provider) RefreshOAuthWithURL(ctx context.Context, tokenURL string, current domain.AuthMaterial) (domain.AuthMaterial, error) {
	refreshTok := strings.TrimSpace(current["refresh_token"])
	clientID := strings.TrimSpace(current["client_id"])
	clientSecret := strings.TrimSpace(current["client_secret"])
	if refreshTok == "" || clientID == "" || clientSecret == "" {
		return nil, errors.New("client_id, client_secret, and refresh_token are required for OAuth refresh")
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshTok},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
	}
	res, err := p.tc.Do(ctx, http.MethodPost, tokenURL, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	}, []byte(form.Encode()), current.Secrets()...)
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("twitch oauth refresh HTTP %d: %s", res.StatusCode, transport.Scrub(string(res.Body), current.Secrets()...))
	}
	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if unmarshalErr := json.Unmarshal(res.Body, &tokenResp); unmarshalErr != nil || tokenResp.AccessToken == "" {
		return nil, errors.New("twitch oauth refresh returned invalid response")
	}
	updated := domain.AuthMaterial{}
	for k, v := range current {
		updated[k] = v
	}
	updated["access_token"] = tokenResp.AccessToken
	if tokenResp.RefreshToken != "" {
		updated["refresh_token"] = tokenResp.RefreshToken
	}
	if tokenResp.ExpiresIn > 0 {
		updated["expires_at"] = p.now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339)
	}
	return updated, nil
}

// Tools exposes curated Twitch Helix MCP tools.
func (p *Provider) Tools() []domain.ToolSpec { return p.tools.Tools() }

// CallTool executes one named Twitch MCP tool.
func (p *Provider) CallTool(ctx context.Context, cfg json.RawMessage, auth domain.AuthProvider, tool string, args json.RawMessage) (string, error) {
	return p.tools.Call(ctx, cfg, auth, tool, args)
}

// TestConnection verifies GET /users (authenticated bot) and resolves broadcaster ID when present.
func (p *Provider) TestConnection(ctx context.Context, raw json.RawMessage, auth domain.AuthMaterial) (domain.ProbeResult, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return domain.ProbeResult{}, err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	bot, err := p.fetchUser(ctx, apiURL, auth, "")
	if err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	broadcasterID := cfg.BroadcasterID
	if broadcasterID == "" && cfg.BroadcasterLogin != "" {
		if bc, bcErr := p.fetchUser(ctx, apiURL, auth, cfg.BroadcasterLogin); bcErr == nil {
			broadcasterID = bc.ID
		}
	}
	return domain.ProbeResult{
		OK:       true,
		BotID:    bot.ID,
		Identity: "@" + bot.Login,
		Detail:   fmt.Sprintf("Authenticated as @%s targeting channel %s (%s)", bot.Login, cfg.BroadcasterLogin, broadcasterID),
	}, nil
}

// RunStream connects to Twitch EventSub WebSocket, subscribes to channel.chat.message, enforces gating/cooldown, and emits events.
func (p *Provider) RunStream(ctx context.Context, inst *domain.Instance, auth domain.AuthProvider, emit func(context.Context, *domain.NormalizedEvent) error) error {
	var cfg Config
	if err := json.Unmarshal(inst.Config, &cfg); err != nil {
		return err
	}
	mat, err := auth.Material(ctx)
	if err != nil {
		return err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return err
	}
	botUser, err := p.fetchUser(ctx, apiURL, mat, "")
	if err != nil {
		return err
	}
	broadcasterID := cfg.BroadcasterID
	if broadcasterID == "" {
		bc, bcErr := p.fetchUser(ctx, apiURL, mat, cfg.BroadcasterLogin)
		if bcErr != nil {
			return fmt.Errorf("resolving broadcaster %q: %w", cfg.BroadcasterLogin, bcErr)
		}
		broadcasterID = bc.ID
	}

	wsURL := strings.TrimSpace(cfg.EventSubURL)
	if wsURL == "" {
		wsURL = p.defaultEventSubURL
	}
	conn, wsResp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: p.tc.HTTPClient()})
	if wsResp != nil && wsResp.Body != nil {
		if closeErr := wsResp.Body.Close(); closeErr != nil {
			return closeErr
		}
	}
	if err != nil {
		return fmt.Errorf("connecting to Twitch EventSub WebSocket: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(websocket.StatusNormalClosure, "bye"); closeErr != nil {
			return
		}
	}()

	// Wait for session_welcome frame.
	var welcome struct {
		Metadata struct {
			MessageType string `json:"message_type"`
		} `json:"metadata"`
		Payload struct {
			Session struct {
				ID string `json:"id"`
			} `json:"session"`
		} `json:"payload"`
	}
	if readErr := wsjson.Read(ctx, conn, &welcome); readErr != nil {
		return readErr
	}
	sessionID := welcome.Payload.Session.ID
	if sessionID == "" {
		return errors.New("twitch EventSub session_welcome missing session.id")
	}
	if _, subErr := p.tc.DoJSON(ctx, http.MethodPost, apiURL+"/eventsub/subscriptions", helixHeaders(mat), map[string]any{
		"type":      "channel.chat.message",
		"version":   "1",
		"condition": map[string]string{"broadcaster_user_id": broadcasterID, "user_id": botUser.ID},
		"transport": map[string]string{"method": "websocket", "session_id": sessionID},
	}, nil, mat.Secrets()...); subErr != nil {
		return fmt.Errorf("subscribing to channel.chat.message: %w", subErr)
	}

	for {
		var msg struct {
			Metadata struct {
				MessageID   string `json:"message_id"`
				MessageType string `json:"message_type"`
			} `json:"metadata"`
			Payload struct {
				Session *struct {
					ReconnectURL string `json:"reconnect_url"`
				} `json:"session"`
				Event json.RawMessage `json:"event"`
			} `json:"payload"`
		}
		if readErr := wsjson.Read(ctx, conn, &msg); readErr != nil {
			return readErr
		}
		if msg.Metadata.MessageType == "session_reconnect" {
			return nil
		}
		if msg.Metadata.MessageType != "notification" || len(msg.Payload.Event) == 0 {
			continue
		}
		ev, ok := p.parseChatNotification(inst, &cfg, botUser.ID, msg.Metadata.MessageID, msg.Payload.Event)
		if !ok {
			continue
		}
		if emitErr := emit(ctx, ev); emitErr != nil {
			return emitErr
		}
	}
}

func (p *Provider) parseChatNotification(inst *domain.Instance, cfg *Config, botUserID, messageID string, raw json.RawMessage) (*domain.NormalizedEvent, bool) {
	var ev struct {
		BroadcasterUserID    string `json:"broadcaster_user_id"`
		BroadcasterUserLogin string `json:"broadcaster_user_login"`
		ChatterUserID        string `json:"chatter_user_id"`
		ChatterUserLogin     string `json:"chatter_user_login"`
		ChatterUserName      string `json:"chatter_user_name"`
		MessageID            string `json:"message_id"`
		Message              struct {
			Text string `json:"text"`
		} `json:"message"`
		Badges []struct {
			SetID string `json:"set_id"`
		} `json:"badges"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, false
	}
	text := strings.TrimSpace(ev.Message.Text)
	if text == "" {
		return nil, false
	}
	roles := make([]string, 0, len(ev.Badges)+1)
	for _, b := range ev.Badges {
		if b.SetID != "" {
			roles = append(roles, strings.ToLower(b.SetID))
		}
	}
	if len(roles) == 0 {
		roles = append(roles, "viewer")
	}

	isBot := (botUserID != "" && ev.ChatterUserID == botUserID) ||
		(cfg.BotLogin != "" && strings.EqualFold(ev.ChatterUserLogin, cfg.BotLogin))
	if isBot {
		return &domain.NormalizedEvent{
			EventID:    intake.DeterministicEventID(p.Kind(), inst.ID, ev.MessageID, messageID),
			Kind:       p.Kind(),
			InstanceID: inst.ID,
			EventType:  eventChatMessage,
			OccurredAt: p.now().UTC(),
			Body:       text,
			Actor:      domain.EventActor{ID: ev.ChatterUserID, Name: ev.ChatterUserLogin, Roles: roles, IsBot: true},
			Raw:        raw,
		}, true
	}

	if cfg.AllowedRoles != "" && !anyCSVFoldMatch(cfg.AllowedRoles, roles) {
		return nil, false
	}
	if cfg.CommandPrefix != "" && !strings.HasPrefix(strings.ToLower(text), strings.ToLower(cfg.CommandPrefix)) && !shared.ContainsMention(text, p.mentionHandle) {
		return nil, false
	}
	if !p.allowCooldown(inst.ID+":"+ev.ChatterUserID, time.Duration(cfg.CooldownSeconds)*time.Second) {
		return nil, false
	}

	evType := eventChatMessage
	if cfg.CommandPrefix != "" && strings.HasPrefix(strings.ToLower(text), strings.ToLower(cfg.CommandPrefix)) {
		evType = eventChatCommand
	} else if shared.ContainsMention(text, p.mentionHandle) {
		evType = eventChatMention
	}
	return &domain.NormalizedEvent{
		EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, ev.MessageID, messageID),
		Kind:        p.Kind(),
		InstanceID:  inst.ID,
		EventType:   evType,
		OccurredAt:  p.now().UTC(),
		Body:        text,
		Instruction: text,
		Actor: domain.EventActor{
			ID:    ev.ChatterUserID,
			Name:  ev.ChatterUserLogin,
			Roles: roles,
			IsBot: false,
		},
		Target: domain.EventTarget{
			Workspace: ev.BroadcasterUserID,
			Channel:   ev.BroadcasterUserLogin,
			ItemID:    ev.MessageID,
		},
		Raw: raw,
	}, true
}

func (p *Provider) allowCooldown(key string, cooldown time.Duration) bool {
	if cooldown <= 0 {
		return true
	}
	now := p.now().UTC()
	p.cooldownMu.Lock()
	defer p.cooldownMu.Unlock()
	if prev, ok := p.cooldowns[key]; ok && now.Sub(prev) < cooldown {
		return false
	}
	if len(p.cooldowns) > 4096 {
		for k, ts := range p.cooldowns {
			if now.Sub(ts) >= cooldown {
				delete(p.cooldowns, k)
			}
		}
	}
	p.cooldowns[key] = now
	return true
}

type helixUser struct {
	ID    string `json:"id"`
	Login string `json:"login"`
}

func (p *Provider) fetchUser(ctx context.Context, apiURL string, mat domain.AuthMaterial, login string) (helixUser, error) {
	u := apiURL + "/users"
	if login != "" {
		u += "?login=" + url.QueryEscape(login)
	}
	var resp struct {
		Data []helixUser `json:"data"`
	}
	if _, err := p.tc.DoJSON(ctx, http.MethodGet, u, helixHeaders(mat), nil, &resp, mat.Secrets()...); err != nil {
		return helixUser{}, err
	}
	if len(resp.Data) == 0 {
		return helixUser{}, errors.New("twitch user not found")
	}
	return resp.Data[0], nil
}

type resolvedContext struct {
	mat    domain.AuthMaterial
	apiURL string
	bot    helixUser
	bcID   string
	cfg    Config
}

func (p *Provider) resolveContext(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider) (resolvedContext, error) {
	var rc resolvedContext
	if err := json.Unmarshal(rawCfg, &rc.cfg); err != nil {
		return rc, err
	}
	var err error
	rc.apiURL, err = shared.ResolveHTTPURL(rc.cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return rc, err
	}
	rc.mat, err = auth.Material(ctx)
	if err != nil {
		return rc, err
	}
	rc.bot, err = p.fetchUser(ctx, rc.apiURL, rc.mat, "")
	if err != nil {
		return rc, err
	}
	rc.bcID = rc.cfg.BroadcasterID
	if rc.bcID == "" {
		bc, bcErr := p.fetchUser(ctx, rc.apiURL, rc.mat, rc.cfg.BroadcasterLogin)
		if bcErr != nil {
			return rc, bcErr
		}
		rc.bcID = bc.ID
	}
	return rc, nil
}

func (p *Provider) sendChatMessage(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Message              string `json:"message"`
		BroadcasterID        string `json:"broadcaster_id"`
		ReplyParentMessageID string `json:"reply_parent_message_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Message) == "" {
		return "", errors.New("message is required")
	}
	rc, err := p.resolveContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	bcID := rc.bcID
	if strings.TrimSpace(args.BroadcasterID) != "" {
		bcID = strings.TrimSpace(args.BroadcasterID)
	}
	msg := truncateRunes(strings.TrimSpace(args.Message), 500)
	payload := map[string]any{
		"broadcaster_id": bcID,
		"sender_id":      rc.bot.ID,
		"message":        msg,
	}
	if strings.TrimSpace(args.ReplyParentMessageID) != "" {
		payload["reply_parent_message_id"] = strings.TrimSpace(args.ReplyParentMessageID)
	}
	var out json.RawMessage
	if _, doErr := p.tc.DoJSON(ctx, http.MethodPost, rc.apiURL+"/chat/messages", helixHeaders(rc.mat), payload, &out, rc.mat.Secrets()...); doErr != nil {
		return "", doErr
	}
	return string(out), nil
}

func (p *Provider) getChatters(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		First int `json:"first"`
	}
	if len(rawArgs) > 0 {
		if unmarshalErr := json.Unmarshal(rawArgs, &args); unmarshalErr != nil {
			return "", unmarshalErr
		}
	}
	rc, err := p.resolveContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	var out json.RawMessage
	u := fmt.Sprintf("%s/chat/chatters?broadcaster_id=%s&moderator_id=%s", rc.apiURL, url.QueryEscape(rc.bcID), url.QueryEscape(rc.bot.ID))
	if args.First > 0 {
		u += fmt.Sprintf("&first=%d", min(args.First, 100))
	}
	if _, doErr := p.tc.DoJSON(ctx, http.MethodGet, u, helixHeaders(rc.mat), nil, &out, rc.mat.Secrets()...); doErr != nil {
		return "", doErr
	}
	return string(out), nil
}

func (p *Provider) getChannelInfo(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, _ json.RawMessage) (string, error) {
	rc, err := p.resolveContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	var out json.RawMessage
	if _, doErr := p.tc.DoJSON(ctx, http.MethodGet, rc.apiURL+"/channels?broadcaster_id="+url.QueryEscape(rc.bcID), helixHeaders(rc.mat), nil, &out, rc.mat.Secrets()...); doErr != nil {
		return "", doErr
	}
	return string(out), nil
}

func (p *Provider) updateChannelTitle(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Title) == "" {
		return "", errors.New("title is required")
	}
	rc, err := p.resolveContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	if _, doErr := p.tc.DoJSON(ctx, http.MethodPatch, rc.apiURL+"/channels?broadcaster_id="+url.QueryEscape(rc.bcID), helixHeaders(rc.mat), map[string]string{"title": args.Title}, nil, rc.mat.Secrets()...); doErr != nil {
		return "", doErr
	}
	return `{"ok":true}`, nil
}

func (p *Provider) getStream(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, _ json.RawMessage) (string, error) {
	rc, err := p.resolveContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	var out json.RawMessage
	if _, doErr := p.tc.DoJSON(ctx, http.MethodGet, rc.apiURL+"/streams?user_id="+url.QueryEscape(rc.bcID), helixHeaders(rc.mat), nil, &out, rc.mat.Secrets()...); doErr != nil {
		return "", doErr
	}
	return string(out), nil
}

func (p *Provider) createClip(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		HasDelay bool `json:"has_delay"`
	}
	if len(rawArgs) > 0 {
		if unmarshalErr := json.Unmarshal(rawArgs, &args); unmarshalErr != nil {
			return "", unmarshalErr
		}
	}
	rc, err := p.resolveContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	var out json.RawMessage
	u := fmt.Sprintf("%s/clips?broadcaster_id=%s&has_delay=%t", rc.apiURL, url.QueryEscape(rc.bcID), args.HasDelay)
	if _, doErr := p.tc.DoJSON(ctx, http.MethodPost, u, helixHeaders(rc.mat), nil, &out, rc.mat.Secrets()...); doErr != nil {
		return "", doErr
	}
	return string(out), nil
}

func helixHeaders(mat domain.AuthMaterial) map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(mat["access_token"]),
		"Client-Id":     strings.TrimSpace(mat["client_id"]),
	}
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

func anyCSVFoldMatch(csv string, items []string) bool {
	for _, item := range items {
		for _, want := range strings.Split(csv, ",") {
			if strings.EqualFold(strings.TrimSpace(want), strings.TrimSpace(item)) {
				return true
			}
		}
	}
	return false
}
