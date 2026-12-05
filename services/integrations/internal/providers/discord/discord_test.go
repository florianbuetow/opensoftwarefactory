package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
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

func TestDiscordToolsGatewayAndWebhook(t *testing.T) {
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/@me":
			_, _ = io.WriteString(w, `{"id":"bot-1","username":"factory-bot"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/channels/ch-1/messages":
			_, _ = io.WriteString(w, `{"id":"msg-99","channel_id":"ch-1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/channels/ch-1/messages":
			_, _ = io.WriteString(w, `[{"id":"msg-1","content":"hello"}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/channels/ch-1/messages/msg-1/threads":
			_, _ = io.WriteString(w, `{"id":"thr-1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/channels/thr-1/messages":
			_, _ = io.WriteString(w, `{"id":"msg-100","channel_id":"thr-1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/guilds/g-1/channels":
			_, _ = io.WriteString(w, `[{"id":"ch-1","name":"ops"}]`)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/reactions/"):
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/gw":
			conn, wsErr := websocket.Accept(w, r, nil)
			if wsErr != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			_ = wsjson.Write(r.Context(), conn, map[string]any{"op": 10, "d": map[string]any{"heartbeat_interval": 1000}})
			var identify map[string]any
			_ = wsjson.Read(r.Context(), conn, &identify)
			_ = wsjson.Write(r.Context(), conn, map[string]any{
				"op": 0,
				"t":  "MESSAGE_CREATE",
				"d": map[string]any{
					"id":         "dmsg-1",
					"guild_id":   "g-1",
					"channel_id": "ch-1",
					"content":    "hey @factory deploy please",
					"author":     map[string]any{"id": "u-1", "username": "alice", "bot": false},
					"member":     map[string]any{"roles": []string{"mod"}},
				},
			})
			_ = conn.Close(websocket.StatusNormalClosure, "done")
		}
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/gw"
	p := New(transport.NewClient(srv.Client(), 5*time.Second, 1<<20), srv.URL, wsURL, "@factory")
	if p.Metadata().Kind != "discord" || len(p.Tools()) != 6 {
		t.Fatalf("unexpected metadata/tools: %d", len(p.Tools()))
	}
	cfgRaw, err := p.ValidateConfig(json.RawMessage(`{"guild_id":"g-1","channels":"ch-1","allowed_roles":"mod","api_url":"`+srv.URL+`","gateway_url":"`+wsURL+`"}`), domain.AuthMaterial{"bot_token": "disc-tok"})
	if err != nil {
		t.Fatalf("ValidateConfig err=%v", err)
	}
	probe, err := p.TestConnection(t.Context(), cfgRaw, domain.AuthMaterial{"bot_token": "disc-tok"})
	if err != nil || !probe.OK || probe.BotID != "bot-1" {
		t.Fatalf("TestConnection=%+v err=%v", probe, err)
	}

	auth := staticAuth{"bot_token": "disc-tok"}
	for _, call := range []struct {
		tool string
		args string
		want string
	}{
		{"discord_send_message", `{"channel_id":"ch-1","content":"hi"}`, `msg-99`},
		{"discord_read_channel", `{"channel_id":"ch-1","limit":5}`, `msg-1`},
		{"discord_create_thread", `{"channel_id":"ch-1","message_id":"msg-1","name":"t"}`, `thr-1`},
		{"discord_reply_thread", `{"thread_id":"thr-1","content":"reply"}`, `msg-100`},
		{"discord_list_channels", `{}`, `ops`},
		{"discord_add_reaction", `{"channel_id":"ch-1","message_id":"msg-1","emoji":"👍"}`, `"ok":true`},
	} {
		out, callErr := p.CallTool(t.Context(), cfgRaw, auth, call.tool, json.RawMessage(call.args))
		if callErr != nil || !strings.Contains(out, call.want) {
			t.Fatalf("tool %s out=%q err=%v", call.tool, out, callErr)
		}
	}

	inst := &domain.Instance{ID: "disc-1", Kind: "discord", Config: cfgRaw}
	var got []*domain.NormalizedEvent
	_ = p.RunStream(t.Context(), inst, auth, func(_ context.Context, ev *domain.NormalizedEvent) error {
		got = append(got, ev)
		return nil
	})
	if len(got) != 1 || got[0].EventType != "mention" || got[0].Actor.Name != "alice" {
		t.Fatalf("RunStream got=%+v", got)
	}

	// Webhook Ed25519 signature check.
	whBody := []byte(`{"id":"wmsg-1","channel_id":"ch-1","content":"hello @factory","author":{"id":"u1","username":"bob","bot":false}}`)
	ts := "1700000000"
	sig := ed25519.Sign(priv, append([]byte(ts), whBody...))
	whEvs, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"public_key": hex.EncodeToString(pub)}, map[string]string{
		"x-signature-timestamp": ts,
		"x-signature-ed25519":   hex.EncodeToString(sig),
	}, whBody)
	if err != nil || len(whEvs) != 1 || whEvs[0].EventType != "mention" {
		t.Fatalf("ParseWebhook=%+v err=%v", whEvs, err)
	}
	// Error & validation paths.
	if _, err := p.ValidateConfig(json.RawMessage(`{}`), domain.AuthMaterial{"bot_token": "x"}); err == nil {
		t.Fatal("expected guild_id required")
	}
	if _, err := p.ValidateConfig(json.RawMessage(`{"guild_id":"g","gateway_url":"http://bad"}`), domain.AuthMaterial{"bot_token": "x"}); err == nil {
		t.Fatal("expected bad gateway URL")
	}
	if _, err := p.CallTool(t.Context(), cfgRaw, auth, "discord_send_message", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected missing args error")
	}
	if _, err := p.CallTool(t.Context(), cfgRaw, auth, "discord_read_channel", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected channel_id error")
	}
	if _, err := p.CallTool(t.Context(), cfgRaw, auth, "discord_create_thread", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected thread args error")
	}
	if _, err := p.CallTool(t.Context(), cfgRaw, auth, "discord_add_reaction", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected reaction args error")
	}
	if _, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"public_key": hex.EncodeToString(pub)}, map[string]string{"x-signature-timestamp": ts, "x-signature-ed25519": "bad"}, whBody); err == nil {
		t.Fatal("expected bad signature error")
	}
	// Channel/role/guild filters & thread reply normalization.
	cfgObj := &Config{GuildID: "g-1", Channels: "ch-1", AllowedRoles: "mod"}
	if _, ok := p.parseMessageCreate(inst, cfgObj, "bot-1", []byte(`{"id":"m","guild_id":"other","channel_id":"ch-1","content":"hi","author":{"id":"u","bot":false}}`)); ok {
		t.Fatal("expected guild mismatch drop")
	}
	if _, ok := p.parseMessageCreate(inst, cfgObj, "bot-1", []byte(`{"id":"m","guild_id":"g-1","channel_id":"other","content":"hi","author":{"id":"u","bot":false}}`)); ok {
		t.Fatal("expected channel filter drop")
	}
	if ev, ok := p.parseMessageCreate(inst, &Config{GuildID: "g-1"}, "bot-1", []byte(`{"id":"m2","guild_id":"g-1","channel_id":"ch-1","content":"reply","thread":{"id":"t1"},"author":{"id":"bot-1","bot":false}}`)); !ok || ev.EventType != "thread_message" || !ev.Actor.IsBot {
		t.Fatalf("expected thread bot message, got ok=%v ev=%+v", ok, ev)
	}
}
