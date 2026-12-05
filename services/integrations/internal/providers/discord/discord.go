// Package discord implements a native multi-instance Discord MCP ToolSet provider and Gateway v10 streamer.
package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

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
	eventMention       = "mention"
	eventMessage       = "message"
	eventThreadMessage = "thread_message"
)

// Config holds non-secret per-instance settings for Discord.
type Config struct {
	GuildID      string `json:"guild_id"`
	Channels     string `json:"channels,omitempty"`
	AllowedRoles string `json:"allowed_roles,omitempty"`
	APIURL       string `json:"api_url,omitempty"`
	GatewayURL   string `json:"gateway_url,omitempty"`
}

// Provider implements native Discord REST MCP tools, Gateway WS streaming, and Interactions webhook parsing.
type Provider struct {
	tc                *transport.Client
	tools             *domain.ToolSet
	now               func() time.Time
	defaultAPIURL     string
	defaultGatewayURL string
	mentionHandle     string
}

// New constructs a native Discord provider configured from integrations YAML settings.
func New(tc *transport.Client, defaultAPIURL, defaultGatewayURL, mentionHandle string) *Provider {
	p := &Provider{
		tc:                tc,
		defaultAPIURL:     strings.TrimRight(strings.TrimSpace(defaultAPIURL), "/"),
		defaultGatewayURL: strings.TrimSpace(defaultGatewayURL),
		mentionHandle:     strings.TrimSpace(mentionHandle),
		now:               time.Now,
	}
	p.tools = domain.NewToolSet(
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "discord_send_message",
				Description: "Send a message to a Discord channel or reply to a message ID",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"channel_id":{"type":"string"},"content":{"type":"string"},"message_reference_id":{"type":"string"}},"required":["channel_id","content"]}`),
			},
			Handler: p.sendMessage,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "discord_read_channel",
				Description: "Read recent messages from a Discord channel",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"channel_id":{"type":"string"},"limit":{"type":"integer"}},"required":["channel_id"]}`),
			},
			Handler: p.readChannel,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "discord_create_thread",
				Description: "Start a Discord thread from a message ID",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"channel_id":{"type":"string"},"message_id":{"type":"string"},"name":{"type":"string"}},"required":["channel_id","message_id","name"]}`),
			},
			Handler: p.createThread,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "discord_reply_thread",
				Description: "Post a reply message inside an existing Discord thread",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"thread_id":{"type":"string"},"content":{"type":"string"}},"required":["thread_id","content"]}`),
			},
			Handler: p.replyThread,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "discord_list_channels",
				Description: "List channels in the configured Discord server",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"guild_id":{"type":"string"}}}`),
			},
			Handler: p.listChannels,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "discord_add_reaction",
				Description: "Add a Unicode or custom emoji reaction to a Discord message",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"channel_id":{"type":"string"},"message_id":{"type":"string"},"emoji":{"type":"string"}},"required":["channel_id","message_id","emoji"]}`),
			},
			Handler: p.addReaction,
		},
	)
	return p
}

// Kind returns the canonical connector identifier.
func (p *Provider) Kind() string { return "discord" }

// Metadata advertises Discord UI schema, intake event types, native MCP tools, and gateway rules.
func (p *Provider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{
		Kind:        p.Kind(),
		DisplayName: "Discord",
		Mode:        "native",
		Description: "Native Discord Bot API v10 MCP toolset with Gateway v10 WebSocket streaming",
		EventTypes:  []string{eventMention, eventMessage, eventThreadMessage},
		Allowlist:   []string{"discord_send_message", "discord_read_channel", "discord_create_thread", "discord_reply_thread", "discord_list_channels", "discord_add_reaction"},
		Denylist:    []string{},
		ConfigFields: []domain.FieldSpec{
			{Name: "guild_id", Label: "Guild (Server) ID", Type: "text", Placeholder: "123456789012345678", Tip: "Discord server ID bound to this connector instance", Required: true},
			{Name: "channels", Label: "Channel IDs", Type: "text", Placeholder: "9876543210, 1122334455", Tip: "Optional comma-separated channel IDs limiting intake events"},
			{Name: "allowed_roles", Label: "Allowed role IDs", Type: "text", Placeholder: "mod-role-id", Tip: "Optional comma-separated Discord role IDs allowed to trigger runs"},
		},
		SecretFields: []domain.FieldSpec{
			{Name: "bot_token", Label: "Bot token", Type: "password", Tip: "Discord Bot token with Message Content intent enabled", Required: true, Secret: true},
			{Name: "public_key", Label: "Interactions public key", Type: "password", Tip: "Optional hex Ed25519 public key verifying Discord webhook interactions", Secret: true},
		},
	}
}

// ValidateConfig validates Discord configuration JSON and bot credentials.
func (p *Provider) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	if strings.TrimSpace(auth["bot_token"]) == "" {
		return nil, errors.New("bot_token secret is required")
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, errors.New("config must be valid JSON")
	}
	cfg.GuildID = strings.TrimSpace(cfg.GuildID)
	if cfg.GuildID == "" {
		return nil, errors.New("guild_id is required")
	}
	cfg.Channels = strings.TrimSpace(cfg.Channels)
	cfg.AllowedRoles = strings.TrimSpace(cfg.AllowedRoles)
	if strings.TrimSpace(cfg.APIURL) != "" {
		u, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
		if err != nil {
			return nil, fmt.Errorf("api_url: %w", err)
		}
		cfg.APIURL = u
	}
	if strings.TrimSpace(cfg.GatewayURL) != "" {
		u, err := url.ParseRequestURI(strings.TrimSpace(cfg.GatewayURL))
		if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") {
			return nil, errors.New("gateway_url must be a ws or wss URL")
		}
		cfg.GatewayURL = u.String()
	}
	return json.Marshal(cfg)
}

// Tools exposes curated Discord MCP tools.
func (p *Provider) Tools() []domain.ToolSpec { return p.tools.Tools() }

// CallTool executes one named Discord MCP tool against Discord REST v10.
func (p *Provider) CallTool(ctx context.Context, cfg json.RawMessage, auth domain.AuthProvider, tool string, args json.RawMessage) (string, error) {
	return p.tools.Call(ctx, cfg, auth, tool, args)
}

// TestConnection verifies GET /users/@me and returns the bot identity.
func (p *Provider) TestConnection(ctx context.Context, raw json.RawMessage, auth domain.AuthMaterial) (domain.ProbeResult, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return domain.ProbeResult{}, err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	var me struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	}
	if _, err := p.tc.DoJSON(ctx, http.MethodGet, apiURL+"/users/@me", botHeaders(auth["bot_token"]), nil, &me, auth.Secrets()...); err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	return domain.ProbeResult{
		OK:       true,
		BotID:    me.ID,
		Identity: me.Username,
		Detail:   fmt.Sprintf("Authenticated as @%s (guild %s)", me.Username, cfg.GuildID),
	}, nil
}

// RunStream connects to Discord Gateway v10 WebSocket, identifies, maintains heartbeats, and emits MESSAGE_CREATE events.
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
	botTok := strings.TrimSpace(mat["bot_token"])
	var me struct {
		ID string `json:"id"`
	}
	if _, doErr := p.tc.DoJSON(ctx, http.MethodGet, apiURL+"/users/@me", botHeaders(botTok), nil, &me, mat.Secrets()...); doErr != nil {
		return doErr
	}

	gwURL := strings.TrimSpace(cfg.GatewayURL)
	if gwURL == "" {
		gwURL = p.defaultGatewayURL
	}
	conn, wsResp, err := websocket.Dial(ctx, gwURL, &websocket.DialOptions{HTTPClient: p.tc.HTTPClient()})
	if wsResp != nil && wsResp.Body != nil {
		if closeErr := wsResp.Body.Close(); closeErr != nil {
			return closeErr
		}
	}
	if err != nil {
		return fmt.Errorf("connecting to Discord Gateway: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(websocket.StatusNormalClosure, "bye"); closeErr != nil {
			return
		}
	}()

	// Read Hello (op 10).
	var hello struct {
		Op int `json:"op"`
		D  struct {
			HeartbeatInterval int `json:"heartbeat_interval"`
		} `json:"d"`
	}
	if helloErr := wsjson.Read(ctx, conn, &hello); helloErr != nil {
		return helloErr
	}
	if hello.D.HeartbeatInterval <= 0 {
		return errors.New("discord gateway hello missing heartbeat_interval")
	}
	hbInterval := time.Duration(hello.D.HeartbeatInterval) * time.Millisecond

	if writeErr := wsjson.Write(ctx, conn, map[string]any{
		"op": 2,
		"d": map[string]any{
			"token":      botTok,
			"intents":    1 | 512 | 32768,
			"properties": map[string]string{"os": "linux", "browser": "opensoftwarefactory", "device": "opensoftwarefactory"},
		},
	}); writeErr != nil {
		return writeErr
	}

	hbCtx, cancelHB := context.WithCancel(ctx)
	defer cancelHB()
	go func() {
		t := time.NewTicker(hbInterval)
		defer t.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-t.C:
				if hbErr := wsjson.Write(hbCtx, conn, map[string]any{"op": 1, "d": nil}); hbErr != nil {
					return
				}
			}
		}
	}()

	for {
		var payload struct {
			T  string          `json:"t"`
			D  json.RawMessage `json:"d"`
			Op int             `json:"op"`
		}
		if readErr := wsjson.Read(ctx, conn, &payload); readErr != nil {
			return readErr
		}
		if payload.Op != 0 || payload.T != "MESSAGE_CREATE" {
			continue
		}
		ev, ok := p.parseMessageCreate(inst, &cfg, me.ID, payload.D)
		if !ok {
			continue
		}
		if emitErr := emit(ctx, ev); emitErr != nil {
			return emitErr
		}
	}
}

// ParseWebhook verifies Ed25519 interaction signatures when configured and normalizes Discord webhook events.
func (p *Provider) ParseWebhook(_ context.Context, inst *domain.Instance, auth domain.AuthMaterial, headers map[string]string, body []byte) ([]*domain.NormalizedEvent, error) {
	if pubHex := strings.TrimSpace(auth["public_key"]); pubHex != "" {
		pubBytes, err := hex.DecodeString(pubHex)
		sigBytes, sigErr := hex.DecodeString(strings.TrimSpace(headers["x-signature-ed25519"]))
		ts := headers["x-signature-timestamp"]
		if err != nil || sigErr != nil || len(pubBytes) != ed25519.PublicKeySize || !ed25519.Verify(pubBytes, append([]byte(ts), body...), sigBytes) {
			return nil, errors.New("invalid Discord Ed25519 signature")
		}
	}
	var cfg Config
	if err := json.Unmarshal(inst.Config, &cfg); err != nil {
		return nil, err
	}
	var msg struct {
		ID        string `json:"id"`
		ChannelID string `json:"channel_id"`
		GuildID   string `json:"guild_id"`
		Content   string `json:"content"`
		Author    struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Bot      bool   `json:"bot"`
		} `json:"author"`
	}
	if err := json.Unmarshal(body, &msg); err != nil || msg.ID == "" {
		return nil, errors.New("invalid Discord webhook JSON")
	}
	evType := eventMessage
	if shared.ContainsMention(msg.Content, p.mentionHandle) {
		evType = eventMention
	}
	return []*domain.NormalizedEvent{{
		EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, msg.ID),
		Kind:        p.Kind(),
		InstanceID:  inst.ID,
		EventType:   evType,
		OccurredAt:  p.now().UTC(),
		Body:        msg.Content,
		Instruction: msg.Content,
		Actor:       domain.EventActor{ID: msg.Author.ID, Name: msg.Author.Username, IsBot: msg.Author.Bot},
		Target:      domain.EventTarget{Workspace: cfg.GuildID, Channel: msg.ChannelID, ItemID: msg.ID},
		Raw:         body,
	}}, nil
}

func (p *Provider) parseMessageCreate(inst *domain.Instance, cfg *Config, botUserID string, raw json.RawMessage) (*domain.NormalizedEvent, bool) {
	var msg struct {
		ID        string `json:"id"`
		GuildID   string `json:"guild_id"`
		ChannelID string `json:"channel_id"`
		Content   string `json:"content"`
		Thread    *struct {
			ID string `json:"id"`
		} `json:"thread"`
		MessageReference *struct {
			MessageID string `json:"message_id"`
		} `json:"message_reference"`
		Author struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Bot      bool   `json:"bot"`
		} `json:"author"`
		Member *struct {
			Roles []string `json:"roles"`
		} `json:"member"`
		Mentions []struct {
			ID string `json:"id"`
		} `json:"mentions"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil || msg.ID == "" {
		return nil, false
	}
	if msg.GuildID != "" && msg.GuildID != cfg.GuildID {
		return nil, false
	}
	if cfg.Channels != "" && !csvContains(cfg.Channels, msg.ChannelID) {
		return nil, false
	}
	var roles []string
	if msg.Member != nil {
		roles = msg.Member.Roles
	}
	if cfg.AllowedRoles != "" && !anyCSVMatch(cfg.AllowedRoles, roles) {
		return nil, false
	}
	mentioned := shared.ContainsMention(msg.Content, p.mentionHandle)
	for _, m := range msg.Mentions {
		if botUserID != "" && m.ID == botUserID {
			mentioned = true
			break
		}
	}
	evType := eventMessage
	if msg.Thread != nil || msg.MessageReference != nil {
		evType = eventThreadMessage
	}
	if mentioned {
		evType = eventMention
	}
	threadID := msg.ChannelID
	if msg.Thread != nil && msg.Thread.ID != "" {
		threadID = msg.Thread.ID
	}
	return &domain.NormalizedEvent{
		EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, msg.ID),
		Kind:        p.Kind(),
		InstanceID:  inst.ID,
		EventType:   evType,
		OccurredAt:  p.now().UTC(),
		Body:        msg.Content,
		Instruction: msg.Content,
		Actor: domain.EventActor{
			ID:    msg.Author.ID,
			Name:  msg.Author.Username,
			Roles: roles,
			IsBot: msg.Author.Bot || (botUserID != "" && msg.Author.ID == botUserID),
		},
		Target: domain.EventTarget{
			Workspace: cfg.GuildID,
			Channel:   msg.ChannelID,
			ThreadID:  threadID,
			ItemID:    msg.ID,
		},
		Raw: raw,
	}, true
}

func (p *Provider) restContext(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider) (Config, string, domain.AuthMaterial, error) {
	var cfg Config
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		return Config{}, "", nil, err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return Config{}, "", nil, err
	}
	mat, err := auth.Material(ctx)
	if err != nil {
		return Config{}, "", nil, err
	}
	return cfg, apiURL, mat, nil
}

func (p *Provider) sendMessage(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		ChannelID          string `json:"channel_id"`
		Content            string `json:"content"`
		MessageReferenceID string `json:"message_reference_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.ChannelID == "" || args.Content == "" {
		return "", errors.New("channel_id and content are required")
	}
	_, apiURL, mat, err := p.restContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	payload := map[string]any{"content": args.Content}
	if args.MessageReferenceID != "" {
		payload["message_reference"] = map[string]string{"message_id": args.MessageReferenceID}
	}
	var out json.RawMessage
	if _, err := p.tc.DoJSON(ctx, http.MethodPost, apiURL+"/channels/"+url.PathEscape(args.ChannelID)+"/messages", botHeaders(mat["bot_token"]), payload, &out, mat.Secrets()...); err != nil {
		return "", err
	}
	return string(out), nil
}

func (p *Provider) readChannel(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		ChannelID string `json:"channel_id"`
		Limit     int    `json:"limit"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.ChannelID == "" {
		return "", errors.New("channel_id is required")
	}
	_, apiURL, mat, err := p.restContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	var out json.RawMessage
	u := fmt.Sprintf("%s/channels/%s/messages", apiURL, url.PathEscape(args.ChannelID))
	if args.Limit > 0 {
		u += fmt.Sprintf("?limit=%d", min(args.Limit, 50))
	}
	if _, err := p.tc.DoJSON(ctx, http.MethodGet, u, botHeaders(mat["bot_token"]), nil, &out, mat.Secrets()...); err != nil {
		return "", err
	}
	return string(out), nil
}

func (p *Provider) createThread(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		ChannelID string `json:"channel_id"`
		MessageID string `json:"message_id"`
		Name      string `json:"name"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.ChannelID == "" || args.MessageID == "" || args.Name == "" {
		return "", errors.New("channel_id, message_id, and name are required")
	}
	_, apiURL, mat, err := p.restContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	var out json.RawMessage
	u := fmt.Sprintf("%s/channels/%s/messages/%s/threads", apiURL, url.PathEscape(args.ChannelID), url.PathEscape(args.MessageID))
	if _, err := p.tc.DoJSON(ctx, http.MethodPost, u, botHeaders(mat["bot_token"]), map[string]string{"name": args.Name}, &out, mat.Secrets()...); err != nil {
		return "", err
	}
	return string(out), nil
}

func (p *Provider) replyThread(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		ThreadID string `json:"thread_id"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.ThreadID == "" || args.Content == "" {
		return "", errors.New("thread_id and content are required")
	}
	encoded, err := json.Marshal(map[string]string{"channel_id": args.ThreadID, "content": args.Content})
	if err != nil {
		return "", err
	}
	return p.sendMessage(ctx, rawCfg, auth, encoded)
}

func (p *Provider) listChannels(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		GuildID string `json:"guild_id"`
	}
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", err
		}
	}
	cfg, apiURL, mat, err := p.restContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	guildID := strings.TrimSpace(args.GuildID)
	if guildID == "" {
		guildID = cfg.GuildID
	}
	var out json.RawMessage
	if _, err := p.tc.DoJSON(ctx, http.MethodGet, apiURL+"/guilds/"+url.PathEscape(guildID)+"/channels", botHeaders(mat["bot_token"]), nil, &out, mat.Secrets()...); err != nil {
		return "", err
	}
	return string(out), nil
}

func (p *Provider) addReaction(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args struct {
		ChannelID string `json:"channel_id"`
		MessageID string `json:"message_id"`
		Emoji     string `json:"emoji"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.ChannelID == "" || args.MessageID == "" || args.Emoji == "" {
		return "", errors.New("channel_id, message_id, and emoji are required")
	}
	_, apiURL, mat, err := p.restContext(ctx, rawCfg, auth)
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("%s/channels/%s/messages/%s/reactions/%s/@me", apiURL, url.PathEscape(args.ChannelID), url.PathEscape(args.MessageID), url.PathEscape(args.Emoji))
	if _, err := p.tc.DoJSON(ctx, http.MethodPut, u, botHeaders(mat["bot_token"]), nil, nil, mat.Secrets()...); err != nil {
		return "", err
	}
	return `{"ok":true}`, nil
}

func botHeaders(token string) map[string]string {
	return map[string]string{"Authorization": "Bot " + strings.TrimSpace(token)}
}

func csvContains(csv, target string) bool {
	for _, item := range strings.Split(csv, ",") {
		if strings.TrimSpace(item) == target {
			return true
		}
	}
	return false
}

func anyCSVMatch(csv string, items []string) bool {
	for _, item := range items {
		if csvContains(csv, item) {
			return true
		}
	}
	return false
}
