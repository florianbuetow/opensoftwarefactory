package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/transport"
)

type staticAuth domain.AuthMaterial

func (s staticAuth) Material(context.Context) (domain.AuthMaterial, error) {
	return domain.AuthMaterial(s), nil
}

func TestTelegramToolsLongPollAndWebhook(t *testing.T) {
	t.Parallel()
	var polls atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot123:abc/getMe":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":123,"username":"ops_bot"}}`)
		case "/bot123:abc/sendMessage":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":77}}`)
		case "/bot123:abc/editMessageText":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":77,"text":"edited"}}`)
		case "/bot123:abc/getChat":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":-1001,"title":"Ops Chat"}}`)
		case "/bot123:abc/sendChatAction":
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
		case "/bot123:abc/getUpdates":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), `"timeout":1`) && polls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"ok":true,"result":[{"update_id":500,"message":{"message_id":10,"date":1700000000,"text":"/build api","chat":{"id":-1001,"title":"Ops Chat"},"from":{"id":900,"username":"alice","is_bot":false}}}]}`)
				return
			}
			if strings.Contains(string(body), `"timeout":1`) {
				cancel()
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":[]}`)
		}
	}))
	t.Cleanup(srv.Close)

	p := New(transport.NewClient(srv.Client(), 5*time.Second, 1<<20), srv.URL, "@factory", 1)
	if p.Metadata().Kind != "telegram" || len(p.Tools()) != 6 {
		t.Fatalf("unexpected tools: %d", len(p.Tools()))
	}
	cfgRaw, err := p.ValidateConfig(json.RawMessage(`{"allowed_chat_ids":"-1001","api_url":"`+srv.URL+`"}`), domain.AuthMaterial{"bot_token": "123:abc"})
	if err != nil {
		t.Fatalf("ValidateConfig err=%v", err)
	}
	probe, err := p.TestConnection(t.Context(), cfgRaw, domain.AuthMaterial{"bot_token": "123:abc"})
	if err != nil || !probe.OK || probe.Identity != "@ops_bot" {
		t.Fatalf("TestConnection=%+v err=%v", probe, err)
	}

	auth := staticAuth{"bot_token": "123:abc"}
	for _, tc := range []struct {
		tool string
		args string
		want string
	}{
		{"telegram_send_message", `{"chat_id":"-1001","text":"hi"}`, `"message_id":77`},
		{"telegram_reply_message", `{"chat_id":"-1001","reply_to_message_id":10,"text":"ack"}`, `"message_id":77`},
		{"telegram_edit_message", `{"chat_id":"-1001","message_id":77,"text":"edited"}`, `edited`},
		{"telegram_get_chat", `{"chat_id":"-1001"}`, `Ops Chat`},
		{"telegram_send_chat_action", `{"chat_id":"-1001","action":"typing"}`, `true`},
		{"telegram_get_updates", `{"offset":0,"limit":1}`, `"ok":true`},
	} {
		out, callErr := p.CallTool(t.Context(), cfgRaw, auth, tc.tool, json.RawMessage(tc.args))
		if callErr != nil || !strings.Contains(out, tc.want) {
			t.Fatalf("%s out=%q err=%v", tc.tool, out, callErr)
		}
	}

	inst := &domain.Instance{ID: "tg-ops", Kind: "telegram", Config: cfgRaw}
	var got []*domain.NormalizedEvent
	_ = p.RunStream(ctx, inst, auth, func(_ context.Context, ev *domain.NormalizedEvent) error {
		got = append(got, ev)
		return nil
	})
	if len(got) != 1 || got[0].EventType != "command" || got[0].Target.Channel != "-1001" {
		t.Fatalf("RunStream got=%+v", got)
	}

	// Secret token webhook check.
	if _, whErr := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"webhook_secret": "tg-sec"}, map[string]string{"x-telegram-bot-api-secret-token": "wrong"}, []byte(`{}`)); whErr == nil {
		t.Fatal("expected webhook secret error")
	}
	whEvs, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"webhook_secret": "tg-sec"}, map[string]string{"x-telegram-bot-api-secret-token": "tg-sec"}, []byte(`{"update_id":501,"message":{"message_id":11,"text":"@factory check","chat":{"id":-1001},"from":{"id":901,"username":"bob"}}}`))
	if err != nil || len(whEvs) != 1 || whEvs[0].EventType != "mention" {
		t.Fatalf("ParseWebhook=%+v err=%v", whEvs, err)
	}
	// Error & validation branches.
	for _, tc := range []struct {
		tool string
		args string
	}{
		{"telegram_send_message", `{}`},
		{"telegram_reply_message", `{}`},
		{"telegram_edit_message", `{}`},
		{"telegram_get_chat", `{}`},
		{"telegram_send_chat_action", `{}`},
		{"telegram_get_updates", `{bad`},
	} {
		if _, err := p.CallTool(t.Context(), cfgRaw, auth, tc.tool, json.RawMessage(tc.args)); err == nil {
			t.Fatalf("expected error for %s", tc.tool)
		}
	}
	if _, err := p.ValidateConfig(json.RawMessage(`{"api_url":"ftp://bad"}`), domain.AuthMaterial{"bot_token": "x"}); err == nil {
		t.Fatal("expected api_url error")
	}
}
