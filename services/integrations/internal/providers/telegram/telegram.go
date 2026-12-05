// Package telegram implements a native multi-instance Telegram Bot API MCP ToolSet provider and getUpdates/webhook ingestion.
package telegram

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/intake"
	"opensoftwarefactory/integrations/internal/providers/shared"
	"opensoftwarefactory/integrations/internal/transport"
)

const (
	eventMessage     = "message"
	eventCommand     = "command"
	eventMention     = "mention"
	eventChannelPost = "channel_post"
)

// Config holds non-secret per-instance settings for Telegram.
type Config struct {
	AllowedChatIDs     string `json:"allowed_chat_ids,omitempty"`
	APIURL             string `json:"api_url,omitempty"`
	PollTimeoutSeconds int    `json:"poll_timeout_seconds"`
}

// Provider implements native Telegram Bot API MCP tools, getUpdates long-polling, and webhook parsing.
type Provider struct {
	tc                 *transport.Client
	tools              *domain.ToolSet
	now                func() time.Time
	defaultAPIURL      string
	mentionHandle      string
	defaultPollTimeout int
}

// New constructs a native Telegram provider configured from integrations YAML settings.
func New(tc *transport.Client, defaultAPIURL, mentionHandle string, defaultPollTimeoutSeconds int) *Provider {
	p := &Provider{
		tc:                 tc,
		defaultAPIURL:      strings.TrimRight(strings.TrimSpace(defaultAPIURL), "/"),
		defaultPollTimeout: defaultPollTimeoutSeconds,
		mentionHandle:      strings.TrimSpace(mentionHandle),
		now:                time.Now,
	}
	p.tools = domain.NewToolSet(
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "telegram_send_message",
				Description: "Send a Telegram message to a chat ID",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"chat_id":{"type":"string"},"text":{"type":"string"},"reply_to_message_id":{"type":"integer"},"message_thread_id":{"type":"integer"},"parse_mode":{"type":"string"}},"required":["chat_id","text"]}`),
			},
			Handler: p.sendMessage,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "telegram_reply_message",
				Description: "Reply directly to a Telegram message in a chat or topic",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"chat_id":{"type":"string"},"reply_to_message_id":{"type":"integer"},"text":{"type":"string"}},"required":["chat_id","reply_to_message_id","text"]}`),
			},
			Handler: p.replyMessage,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "telegram_edit_message",
				Description: "Edit a previously sent Telegram message",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"chat_id":{"type":"string"},"message_id":{"type":"integer"},"text":{"type":"string"}},"required":["chat_id","message_id","text"]}`),
			},
			Handler: p.editMessage,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "telegram_get_chat",
				Description: "Fetch metadata for a Telegram chat or group",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"chat_id":{"type":"string"}},"required":["chat_id"]}`),
			},
			Handler: p.getChat,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "telegram_get_updates",
				Description: "Inspect recent updates delivered to this Telegram bot",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"offset":{"type":"integer"},"limit":{"type":"integer"}}}`),
			},
			Handler: p.getUpdates,
		},
		domain.ToolSpecHandler{
			Spec: domain.ToolSpec{
				Name:        "telegram_send_chat_action",
				Description: "Send a chat action indicator such as typing to a Telegram chat",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"chat_id":{"type":"string"},"action":{"type":"string"}},"required":["chat_id","action"]}`),
			},
			Handler: p.sendChatAction,
		},
	)
	return p
}

// Kind returns the canonical connector identifier.
func (p *Provider) Kind() string { return "telegram" }

// Metadata advertises Telegram UI schema, event types, and native MCP tools.
func (p *Provider) Metadata() domain.ProviderMetadata {
	return domain.ProviderMetadata{
		Kind:        p.Kind(),
		DisplayName: "Telegram",
		Mode:        "native",
		Description: "Native Telegram Bot API MCP toolset with getUpdates long polling and secret-token webhooks",
		EventTypes:  []string{eventMessage, eventCommand, eventMention, eventChannelPost},
		Allowlist:   []string{"telegram_send_message", "telegram_reply_message", "telegram_edit_message", "telegram_get_chat", "telegram_get_updates", "telegram_send_chat_action"},
		Denylist:    []string{},
		ConfigFields: []domain.FieldSpec{
			{Name: "allowed_chat_ids", Label: "Allowed chat IDs", Type: "text", Placeholder: "-1001234567890", Tip: "Optional comma-separated Telegram chat or group IDs limiting intake"},
			{Name: "poll_timeout_seconds", Label: "Long-poll timeout", Type: "minutes", Placeholder: "1", Tip: "Long-poll duration while waiting for Telegram Bot API getUpdates"},
		},
		SecretFields: []domain.FieldSpec{
			{Name: "bot_token", Label: "Bot token", Type: "password", Tip: "Telegram BotFather API token for this bot account", Required: true, Secret: true},
			{Name: "webhook_secret", Label: "Webhook secret token", Type: "password", Tip: "Optional secret verified against X-Telegram-Bot-Api-Secret-Token", Secret: true},
		},
	}
}

// ValidateConfig validates Telegram configuration JSON and bot_token secret.
func (p *Provider) ValidateConfig(raw json.RawMessage, auth domain.AuthMaterial) (json.RawMessage, error) {
	if strings.TrimSpace(auth["bot_token"]) == "" {
		return nil, errors.New("bot_token secret is required")
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, errors.New("config must be valid JSON")
	}
	cfg.AllowedChatIDs = strings.TrimSpace(cfg.AllowedChatIDs)
	if cfg.PollTimeoutSeconds <= 0 {
		cfg.PollTimeoutSeconds = p.defaultPollTimeout
	}
	if cfg.PollTimeoutSeconds <= 0 {
		return nil, errors.New("poll_timeout_seconds must be positive")
	}
	if strings.TrimSpace(cfg.APIURL) != "" {
		u, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
		if err != nil {
			return nil, fmt.Errorf("api_url: %w", err)
		}
		cfg.APIURL = u
	}
	return json.Marshal(cfg)
}

// Tools exposes curated Telegram MCP tools.
func (p *Provider) Tools() []domain.ToolSpec { return p.tools.Tools() }

// CallTool executes one named Telegram MCP tool against Telegram Bot API.
func (p *Provider) CallTool(ctx context.Context, cfg json.RawMessage, auth domain.AuthProvider, tool string, args json.RawMessage) (string, error) {
	return p.tools.Call(ctx, cfg, auth, tool, args)
}

// TestConnection verifies GET /bot<token>/getMe and returns bot username and ID.
func (p *Provider) TestConnection(ctx context.Context, raw json.RawMessage, auth domain.AuthMaterial) (domain.ProbeResult, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return domain.ProbeResult{}, err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return domain.ProbeResult{}, err
	}
	me, err := p.callGetMe(ctx, apiURL, auth["bot_token"], auth.Secrets()...)
	if err != nil {
		return domain.ProbeResult{OK: false, Detail: err.Error()}, err
	}
	return domain.ProbeResult{
		OK:       true,
		BotID:    strconv.FormatInt(me.ID, 10),
		Identity: "@" + me.Username,
		Detail:   fmt.Sprintf("Authenticated as @%s", me.Username),
	}, nil
}

type tgUpdate struct {
	Message     *tgMessage `json:"message"`
	EditedMsg   *tgMessage `json:"edited_message"`
	ChannelPost *tgMessage `json:"channel_post"`
	UpdateID    int64      `json:"update_id"`
}

type tgMessage struct {
	From *struct {
		Username string `json:"username"`
		ID       int64  `json:"id"`
		IsBot    bool   `json:"is_bot"`
	} `json:"from"`
	Text    string `json:"text"`
	Caption string `json:"caption"`
	Chat    struct {
		Title string `json:"title"`
		ID    int64  `json:"id"`
	} `json:"chat"`
	MessageID int64 `json:"message_id"`
	ThreadID  int64 `json:"message_thread_id"`
	Date      int64 `json:"date"`
}

// RunStream runs long-polling getUpdates, advancing offset only after emission succeeds.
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
	token := strings.TrimSpace(mat["bot_token"])
	me, err := p.callGetMe(ctx, apiURL, token, mat.Secrets()...)
	if err != nil {
		return err
	}

	var offset int64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var resp struct {
			Result []tgUpdate `json:"result"`
			OK     bool       `json:"ok"`
		}
		u := fmt.Sprintf("%s/bot%s/getUpdates", apiURL, token)
		if _, doErr := p.tc.DoJSON(ctx, http.MethodPost, u, nil, map[string]any{
			"offset":  offset,
			"limit":   50,
			"timeout": cfg.PollTimeoutSeconds,
		}, &resp, mat.Secrets()...); doErr != nil {
			return doErr
		}
		for i := range resp.Result {
			upd := &resp.Result[i]
			ev, ok := p.normalizeUpdate(inst, &cfg, me.ID, upd)
			if ok {
				if emitErr := emit(ctx, ev); emitErr != nil {
					return emitErr
				}
			}
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
		}
	}
}

// ParseWebhook validates X-Telegram-Bot-Api-Secret-Token and normalizes incoming Telegram Update JSON.
func (p *Provider) ParseWebhook(_ context.Context, inst *domain.Instance, auth domain.AuthMaterial, headers map[string]string, body []byte) ([]*domain.NormalizedEvent, error) {
	if secret := strings.TrimSpace(auth["webhook_secret"]); secret != "" {
		got := strings.TrimSpace(headers["x-telegram-bot-api-secret-token"])
		if len(got) != len(secret) || subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
			return nil, errors.New("invalid X-Telegram-Bot-Api-Secret-Token header")
		}
	}
	var cfg Config
	if err := json.Unmarshal(inst.Config, &cfg); err != nil {
		return nil, err
	}
	var upd tgUpdate
	if err := json.Unmarshal(body, &upd); err != nil {
		return nil, fmt.Errorf("invalid Telegram update JSON: %w", err)
	}
	ev, ok := p.normalizeUpdate(inst, &cfg, 0, &upd)
	if !ok {
		return nil, nil
	}
	return []*domain.NormalizedEvent{ev}, nil
}

func (p *Provider) normalizeUpdate(inst *domain.Instance, cfg *Config, botID int64, upd *tgUpdate) (*domain.NormalizedEvent, bool) {
	msg := upd.Message
	evType := eventMessage
	switch {
	case msg != nil:
	case upd.EditedMsg != nil:
		msg = upd.EditedMsg
	case upd.ChannelPost != nil:
		msg = upd.ChannelPost
		evType = eventChannelPost
	default:
		return nil, false
	}
	chatID := strconv.FormatInt(msg.Chat.ID, 10)
	if cfg.AllowedChatIDs != "" && !csvContains(cfg.AllowedChatIDs, chatID) {
		return nil, false
	}
	text := msg.Text
	if text == "" {
		text = msg.Caption
	}
	if strings.HasPrefix(strings.TrimSpace(text), "/") {
		evType = eventCommand
	} else if shared.ContainsMention(text, p.mentionHandle) {
		evType = eventMention
	}
	actor := domain.EventActor{}
	if msg.From != nil {
		actor.ID = strconv.FormatInt(msg.From.ID, 10)
		actor.Name = msg.From.Username
		actor.IsBot = msg.From.IsBot || (botID > 0 && msg.From.ID == botID)
	}
	occurred := p.now().UTC()
	if msg.Date > 0 {
		occurred = time.Unix(msg.Date, 0).UTC()
	}
	threadID := ""
	if msg.ThreadID > 0 {
		threadID = strconv.FormatInt(msg.ThreadID, 10)
	}
	raw, err := json.Marshal(upd)
	if err != nil {
		return nil, false
	}
	return &domain.NormalizedEvent{
		EventID:     intake.DeterministicEventID(p.Kind(), inst.ID, strconv.FormatInt(upd.UpdateID, 10), chatID, strconv.FormatInt(msg.MessageID, 10)),
		Kind:        p.Kind(),
		InstanceID:  inst.ID,
		EventType:   evType,
		OccurredAt:  occurred,
		Title:       msg.Chat.Title,
		Body:        text,
		Instruction: text,
		Actor:       actor,
		Target: domain.EventTarget{
			Channel:  chatID,
			ThreadID: threadID,
			ItemID:   strconv.FormatInt(msg.MessageID, 10),
		},
		Raw: raw,
	}, true
}

type tgUser struct {
	Username string `json:"username"`
	ID       int64  `json:"id"`
}

func (p *Provider) callGetMe(ctx context.Context, apiURL, token string, secrets ...string) (tgUser, error) {
	var resp struct {
		Result tgUser `json:"result"`
		OK     bool   `json:"ok"`
	}
	if _, err := p.tc.DoJSON(ctx, http.MethodGet, fmt.Sprintf("%s/bot%s/getMe", apiURL, strings.TrimSpace(token)), nil, nil, &resp, secrets...); err != nil {
		return resp.Result, err
	}
	if !resp.OK {
		return resp.Result, errors.New("telegram getMe returned ok=false")
	}
	return resp.Result, nil
}

func (p *Provider) callBotMethod(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, method string, payload any) (string, error) {
	var cfg Config
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		return "", err
	}
	apiURL, err := shared.ResolveHTTPURL(cfg.APIURL, p.defaultAPIURL)
	if err != nil {
		return "", err
	}
	mat, err := auth.Material(ctx)
	if err != nil {
		return "", err
	}
	var out json.RawMessage
	u := fmt.Sprintf("%s/bot%s/%s", apiURL, strings.TrimSpace(mat["bot_token"]), method)
	if _, err := p.tc.DoJSON(ctx, http.MethodPost, u, nil, payload, &out, mat.Secrets()...); err != nil {
		return "", err
	}
	return string(out), nil
}

func (p *Provider) sendMessage(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args map[string]any
	if err := json.Unmarshal(rawArgs, &args); err != nil || args["chat_id"] == nil || args["text"] == nil {
		return "", errors.New("chat_id and text are required")
	}
	return p.callBotMethod(ctx, rawCfg, auth, "sendMessage", args)
}

func (p *Provider) replyMessage(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args map[string]any
	if err := json.Unmarshal(rawArgs, &args); err != nil || args["chat_id"] == nil || args["reply_to_message_id"] == nil || args["text"] == nil {
		return "", errors.New("chat_id, reply_to_message_id, and text are required")
	}
	return p.callBotMethod(ctx, rawCfg, auth, "sendMessage", args)
}

func (p *Provider) editMessage(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args map[string]any
	if err := json.Unmarshal(rawArgs, &args); err != nil || args["chat_id"] == nil || args["message_id"] == nil || args["text"] == nil {
		return "", errors.New("chat_id, message_id, and text are required")
	}
	return p.callBotMethod(ctx, rawCfg, auth, "editMessageText", args)
}

func (p *Provider) getChat(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args map[string]any
	if err := json.Unmarshal(rawArgs, &args); err != nil || args["chat_id"] == nil {
		return "", errors.New("chat_id is required")
	}
	return p.callBotMethod(ctx, rawCfg, auth, "getChat", args)
}

func (p *Provider) getUpdates(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args map[string]any
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", err
		}
	}
	return p.callBotMethod(ctx, rawCfg, auth, "getUpdates", args)
}

func (p *Provider) sendChatAction(ctx context.Context, rawCfg json.RawMessage, auth domain.AuthProvider, rawArgs json.RawMessage) (string, error) {
	var args map[string]any
	if err := json.Unmarshal(rawArgs, &args); err != nil || args["chat_id"] == nil || args["action"] == nil {
		return "", errors.New("chat_id and action are required")
	}
	return p.callBotMethod(ctx, rawCfg, auth, "sendChatAction", args)
}

func csvContains(csv, target string) bool {
	for _, item := range strings.Split(csv, ",") {
		if strings.TrimSpace(item) == target {
			return true
		}
	}
	return false
}
