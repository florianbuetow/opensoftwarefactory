package slack

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestSlackSocketModeMCPAndWebhook(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var acks []string
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth.test":
			_, _ = io.WriteString(w, `{"ok":true,"team":"Acme","user":"factorybot","user_id":"U_BOT","bot_id":"B_BOT"}`)
		case "/api/apps.connections.open":
			wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/ws"
			_, _ = fmt.Fprintf(w, `{"ok":true,"url":%q}`, wsURL)
		case "/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			_ = wsjson.Write(r.Context(), conn, map[string]any{"type": "hello"})
			_ = wsjson.Write(r.Context(), conn, map[string]any{
				"envelope_id": "env-1",
				"type":        "events_api",
				"payload": map[string]any{
					"type":     "event_callback",
					"event_id": "Ev1",
					"team_id":  "T1",
					"event": map[string]any{
						"type":    "app_mention",
						"user":    "U_HUMAN",
						"channel": "C1",
						"text":    "hey @factory fix tests",
						"ts":      "1700.1",
					},
				},
			})
			var ack struct {
				EnvelopeID string `json:"envelope_id"`
			}
			if wsjson.Read(r.Context(), conn, &ack) == nil {
				mu.Lock()
				acks = append(acks, ack.EnvelopeID)
				mu.Unlock()
			}
			// Also send a bot self-message to test Actor.IsBot tagging.
			_ = wsjson.Write(r.Context(), conn, map[string]any{
				"envelope_id": "env-2",
				"type":        "events_api",
				"payload": map[string]any{
					"type":     "event_callback",
					"event_id": "Ev2",
					"team_id":  "T1",
					"event": map[string]any{
						"type":    "message",
						"bot_id":  "B_BOT",
						"channel": "C1",
						"text":    "bot reply",
						"ts":      "1700.2",
					},
				},
			})
			_ = wsjson.Read(r.Context(), conn, &ack)
			_ = wsjson.Write(r.Context(), conn, map[string]any{"type": "disconnect"})
		case "/mcp":
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "initialize":
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}`)
			case "tools/list":
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"slack_send_message","description":"send","inputSchema":{"type":"object"}}]}}`)
			}
		}
	}))
	srvURL = srv.URL
	t.Cleanup(srv.Close)

	now := time.Unix(1_700_000_000, 0).UTC()
	p := New(transport.NewClient(srv.Client(), 5*time.Second, 1<<20), srv.URL+"/api", srv.URL+"/mcp", "@factory", 5*time.Minute)
	p.now = func() time.Time { return now }
	if meta := p.Metadata(); meta.Kind != "slack" || len(meta.EventTypes) == 0 {
		t.Fatalf("unexpected slack metadata: %+v", meta)
	}

	cfgRaw, err := p.ValidateConfig(json.RawMessage(`{"workspace":"acme","channels":"C1"}`), domain.AuthMaterial{"bot_token": "xoxb-1", "app_token": "xapp-1"})
	if err != nil {
		t.Fatalf("ValidateConfig err=%v", err)
	}
	probe, err := p.TestConnection(t.Context(), cfgRaw, domain.AuthMaterial{"bot_token": "xoxb-1"})
	if err != nil || !probe.OK || probe.BotID != "B_BOT" {
		t.Fatalf("TestConnection=%+v err=%v", probe, err)
	}
	up, err := p.MCPTarget(t.Context(), cfgRaw, staticAuth{"bot_token": "xoxb-1"})
	if err != nil || up.Headers["Authorization"] != "Bearer xoxb-1" {
		t.Fatalf("MCPTarget=%+v err=%v", up, err)
	}

	inst := &domain.Instance{ID: "slack-1", Kind: "slack", Config: cfgRaw}
	var emitted []*domain.NormalizedEvent
	err = p.RunStream(t.Context(), inst, staticAuth{"bot_token": "xoxb-1", "app_token": "xapp-1"}, func(_ context.Context, ev *domain.NormalizedEvent) error {
		emitted = append(emitted, ev)
		return nil
	})
	if err != nil || len(emitted) != 2 {
		t.Fatalf("RunStream emitted=%+v err=%v", emitted, err)
	}
	if emitted[0].EventType != "mention" || emitted[0].Actor.IsBot || !emitted[1].Actor.IsBot {
		t.Fatalf("unexpected emitted events: %+v", emitted)
	}
	mu.Lock()
	ackCount := len(acks)
	mu.Unlock()
	if ackCount == 0 || acks[0] != "env-1" {
		t.Fatalf("expected Socket Mode ACK for env-1, got %v", acks)
	}

	// Webhook HMAC signature check.
	whBody := []byte(`{"type":"event_callback","event_id":"Ev3","team_id":"T1","event":{"type":"app_mention","user":"U1","channel":"C1","text":"hi","ts":"1700.3"}}`)
	ts := fmt.Sprintf("%d", now.Unix())
	mac := hmac.New(sha256.New, []byte("sign-sec"))
	_, _ = mac.Write([]byte("v0:" + ts + ":" + string(whBody)))
	sig := "v0=" + hex.EncodeToString(mac.Sum(nil))
	whEvents, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"signing_secret": "sign-sec"}, map[string]string{
		"x-slack-request-timestamp": ts,
		"x-slack-signature":         sig,
	}, whBody)
	if err != nil || len(whEvents) != 1 || whEvents[0].EventType != "mention" {
		t.Fatalf("ParseWebhook=%+v err=%v", whEvents, err)
	}
	// Validation errors, channel filtering, stale webhook rejection.
	for _, raw := range []string{`{}`, `{"workspace":"acme","api_url":"ftp://bad"}`, `{"workspace":"acme","mcp_url":"ftp://bad"}`} {
		if _, err := p.ValidateConfig(json.RawMessage(raw), domain.AuthMaterial{"bot_token": "x"}); err == nil {
			t.Fatalf("expected error for %s", raw)
		}
	}
	if _, err := p.ValidateConfig(json.RawMessage(`{"workspace":"acme"}`), domain.AuthMaterial{}); err == nil {
		t.Fatal("expected missing bot_token error")
	}
	if _, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"signing_secret": "sign-sec"}, map[string]string{
		"x-slack-request-timestamp": "100",
		"x-slack-signature":         sig,
	}, whBody); err == nil {
		t.Fatal("expected stale timestamp error")
	}
	otherChBody := []byte(`{"type":"event_callback","event_id":"Ev4","event":{"type":"message","user":"U1","channel":"C999","text":"hi","ts":"1700.4"}}`)
	if evs, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{}, map[string]string{}, otherChBody); err != nil || len(evs) != 0 {
		t.Fatalf("expected filtered channel empty, got %+v err=%v", evs, err)
	}
	reactBody := []byte(`{"type":"event_callback","event_id":"Ev5","event":{"type":"reaction_added","user":"U1","channel":"C1","reaction":"rocket","ts":"1700.5"}}`)
	if evs, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{}, map[string]string{}, reactBody); err != nil || len(evs) != 1 || evs[0].EventType != "reaction_added" {
		t.Fatalf("reaction_added=%+v err=%v", evs, err)
	}
	if _, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{}, map[string]string{}, []byte(`{bad`)); err == nil {
		t.Fatal("expected JSON parse error")
	}
	if _, err := p.MCPTarget(t.Context(), json.RawMessage(`{"mcp_url":"ftp://bad"}`), staticAuth{"bot_token": "x"}); err == nil {
		t.Fatal("expected bad mcp_url error")
	}
	if _, err := p.MCPTarget(t.Context(), json.RawMessage(`{}`), staticAuth{}); err == nil {
		t.Fatal("expected missing bot_token error")
	}
	if _, err := p.TestConnection(t.Context(), json.RawMessage(`{"api_url":"ftp://bad"}`), domain.AuthMaterial{"bot_token": "x"}); err == nil {
		t.Fatal("expected bad api_url error")
	}
}
