package twitch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/transport"
)

type staticAuth domain.AuthMaterial

func (s staticAuth) Material(context.Context) (domain.AuthMaterial, error) {
	return domain.AuthMaterial(s), nil
}

func TestTwitchToolsEventSubGatingCooldownAndOAuthRefresh(t *testing.T) {
	t.Parallel()
	var subCreated bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/helix/users":
			if r.URL.Query().Get("login") == "streamer" {
				_, _ = io.WriteString(w, `{"data":[{"id":"bc-1","login":"streamer"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"bot-9","login":"factorybot"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/helix/chat/messages":
			_, _ = io.WriteString(w, `{"data":[{"message_id":"tw-msg-1","is_sent":true}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/helix/chat/chatters":
			_, _ = io.WriteString(w, `{"data":[{"user_login":"viewer1"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/helix/channels":
			_, _ = io.WriteString(w, `{"data":[{"broadcaster_id":"bc-1","title":"Coding stream"}]}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/helix/channels":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/helix/streams":
			_, _ = io.WriteString(w, `{"data":[{"id":"st-1","type":"live"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/helix/clips":
			_, _ = io.WriteString(w, `{"data":[{"id":"clip-1"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/helix/eventsub/subscriptions":
			subCreated = true
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"data":[{"id":"sub-1"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/oauth2/token":
			_, _ = io.WriteString(w, `{"access_token":"tw-fresh","refresh_token":"tw-ref-2","expires_in":14400}`)
		case r.URL.Path == "/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			_ = wsjson.Write(r.Context(), conn, map[string]any{
				"metadata": map[string]string{"message_type": "session_welcome"},
				"payload":  map[string]any{"session": map[string]string{"id": "es-sess-1"}},
			})
			// Mod allowed, triggers command.
			_ = wsjson.Write(r.Context(), conn, map[string]any{
				"metadata": map[string]string{"message_id": "m1", "message_type": "notification"},
				"payload": map[string]any{"event": map[string]any{
					"broadcaster_user_id": "bc-1", "broadcaster_user_login": "streamer",
					"chatter_user_id": "u-mod", "chatter_user_login": "moduser",
					"message_id": "cm1", "message": map[string]string{"text": "!factory fix bug"},
					"badges": []map[string]string{{"set_id": "moderator"}},
				}},
			})
			// Same mod within cooldown -> dropped.
			_ = wsjson.Write(r.Context(), conn, map[string]any{
				"metadata": map[string]string{"message_id": "m2", "message_type": "notification"},
				"payload": map[string]any{"event": map[string]any{
					"broadcaster_user_id": "bc-1", "broadcaster_user_login": "streamer",
					"chatter_user_id": "u-mod", "chatter_user_login": "moduser",
					"message_id": "cm2", "message": map[string]string{"text": "!factory second"},
					"badges": []map[string]string{{"set_id": "moderator"}},
				}},
			})
			// Unprivileged viewer -> dropped by allowed_roles.
			_ = wsjson.Write(r.Context(), conn, map[string]any{
				"metadata": map[string]string{"message_id": "m3", "message_type": "notification"},
				"payload": map[string]any{"event": map[string]any{
					"broadcaster_user_id": "bc-1", "broadcaster_user_login": "streamer",
					"chatter_user_id": "u-view", "chatter_user_login": "viewer",
					"message_id": "cm3", "message": map[string]string{"text": "!factory hijack"},
					"badges": []map[string]string{},
				}},
			})
			_ = wsjson.Write(r.Context(), conn, map[string]any{"metadata": map[string]string{"message_type": "session_reconnect"}})
		}
	}))
	t.Cleanup(srv.Close)

	now := time.Unix(1_700_000_000, 0).UTC()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	p := New(transport.NewClient(srv.Client(), 5*time.Second, 1<<20), srv.URL+"/helix", srv.URL+"/oauth2/token", wsURL, "@factory", 15)
	p.now = func() time.Time { return now }

	if p.Metadata().Kind != "twitch" || len(p.Tools()) != 6 {
		t.Fatalf("unexpected tools count: %d", len(p.Tools()))
	}
	cfgRaw, err := p.ValidateConfig(json.RawMessage(`{"broadcaster_login":"streamer","allowed_roles":"broadcaster, moderator","command_prefix":"!factory","api_url":"`+srv.URL+`/helix","token_url":"`+srv.URL+`/oauth2/token","eventsub_url":"`+wsURL+`"}`), domain.AuthMaterial{"client_id": "cid", "access_token": "tok"})
	if err != nil {
		t.Fatalf("ValidateConfig err=%v", err)
	}
	probe, err := p.TestConnection(t.Context(), cfgRaw, domain.AuthMaterial{"client_id": "cid", "access_token": "tok"})
	if err != nil || !probe.OK || probe.BotID != "bot-9" {
		t.Fatalf("TestConnection=%+v err=%v", probe, err)
	}

	auth := staticAuth{"client_id": "cid", "access_token": "tok"}
	for _, tc := range []struct {
		tool string
		args string
		want string
	}{
		{"twitch_send_chat_message", `{"message":"hello ` + strings.Repeat("x", 520) + `"}`, `tw-msg-1`},
		{"twitch_get_chatters", `{"first":10}`, `viewer1`},
		{"twitch_get_channel_info", `{}`, `Coding stream`},
		{"twitch_update_channel_title", `{"title":"New"}`, `"ok":true`},
		{"twitch_get_stream", `{}`, `st-1`},
		{"twitch_create_clip", `{}`, `clip-1`},
	} {
		out, callErr := p.CallTool(t.Context(), cfgRaw, auth, tc.tool, json.RawMessage(tc.args))
		if callErr != nil || !strings.Contains(out, tc.want) {
			t.Fatalf("%s out=%q err=%v", tc.tool, out, callErr)
		}
	}

	// OAuth refresh test.
	refreshed, err := p.RefreshOAuth(t.Context(), domain.AuthMaterial{"client_id": "cid", "client_secret": "csec", "refresh_token": "ref1", "access_token": "old"})
	if err != nil || refreshed["access_token"] != "tw-fresh" || refreshed["refresh_token"] != "tw-ref-2" || refreshed["expires_at"] == "" {
		t.Fatalf("RefreshOAuth=%+v err=%v", refreshed, err)
	}

	inst := &domain.Instance{ID: "tw-1", Kind: "twitch", Config: cfgRaw}
	var events []*domain.NormalizedEvent
	err = p.RunStream(t.Context(), inst, auth, func(_ context.Context, ev *domain.NormalizedEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil || !subCreated || len(events) != 1 || events[0].EventType != "chat.command" || events[0].Actor.Name != "moduser" {
		t.Fatalf("RunStream sub=%v events=%+v err=%v", subCreated, events, err)
	}
	// Validation errors and tool input errors.
	for _, raw := range []string{`{}`, `{"broadcaster_login":"s","api_url":"ftp://bad"}`, `{"broadcaster_login":"s","eventsub_url":"http://bad"}`} {
		if _, err := p.ValidateConfig(json.RawMessage(raw), domain.AuthMaterial{"client_id": "c", "access_token": "t"}); err == nil {
			t.Fatalf("expected error for %s", raw)
		}
	}
	if _, err := p.CallTool(t.Context(), cfgRaw, auth, "twitch_send_chat_message", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected message required error")
	}
	if _, err := p.CallTool(t.Context(), cfgRaw, auth, "twitch_update_channel_title", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected title required error")
	}
	if truncateRunes("abc", 5) != "abc" || truncateRunes("abcdef", 3) != "abc" {
		t.Fatal("truncateRunes mismatch")
	}
	// Bot self-loop & mention event type classification & cooldown pruning.
	cfgObj := &Config{BroadcasterLogin: "streamer", BotLogin: "factorybot", CooldownSeconds: 10}
	if ev, ok := p.parseChatNotification(inst, cfgObj, "bot-9", "m4", []byte(`{"chatter_user_id":"bot-9","chatter_user_login":"factorybot","message_id":"cm4","message":{"text":"echo"},"badges":[]}`)); !ok || !ev.Actor.IsBot {
		t.Fatalf("expected IsBot=true, got ok=%v ev=%+v", ok, ev)
	}
	if ev, ok := p.parseChatNotification(inst, cfgObj, "bot-9", "m5", []byte(`{"chatter_user_id":"u-5","chatter_user_login":"viewer","message_id":"cm5","message":{"text":"yo @factory"},"badges":[]}`)); !ok || ev.EventType != "chat.mention" {
		t.Fatalf("expected chat.mention, got ok=%v ev=%+v", ok, ev)
	}
	if _, err := p.CallTool(t.Context(), cfgRaw, auth, "twitch_send_chat_message", json.RawMessage(`{"message":"reply","broadcaster_id":"bc-9","reply_parent_message_id":"cm1"}`)); err != nil {
		t.Fatalf("reply tool err=%v", err)
	}
}
