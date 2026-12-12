package linear

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

func TestLinearProviderLifecyclePollAndWebhook(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "viewer") {
				_, _ = io.WriteString(w, `{"data":{"viewer":{"id":"usr-bot","name":"Factory Bot","email":"bot@acme.io"}}}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"issues":{"nodes":[
				{"id":"i1","identifier":"ENG-1","title":"Crash","description":"Need @factory fix","url":"https://linear.app/acme/ENG-1","createdAt":"2026-12-03T10:01:00Z","updatedAt":"2026-12-03T10:02:00Z","team":{"key":"ENG"},"state":{"name":"Todo"},"creator":{"id":"usr-alice","name":"Alice"},"labels":{"nodes":[{"name":"bug"}]}},
				{"id":"i2","identifier":"ENG-2","title":"Self","description":"loop","url":"https://linear.app/acme/ENG-2","createdAt":"2026-12-03T10:01:00Z","updatedAt":"2026-12-03T10:02:00Z","team":{"key":"ENG"},"state":{"name":"Todo"},"creator":{"id":"usr-bot","name":"Factory Bot"},"labels":{"nodes":[]}},
				{"id":"i3","identifier":"OPS-1","title":"Ignored team","description":"","url":"https://linear.app/acme/OPS-1","createdAt":"2026-12-03T10:01:00Z","updatedAt":"2026-12-03T10:02:00Z","team":{"key":"OPS"},"state":{"name":"Todo"}}
			]}}}`)
		case "/mcp":
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "initialize":
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}`)
			case "tools/list":
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"list_issues","description":"list","inputSchema":{"type":"object"}}]}}`)
			}
		}
	}))
	t.Cleanup(srv.Close)

	p := New(transport.NewClient(srv.Client(), 5*time.Second, 1<<20), srv.URL+"/graphql", srv.URL+"/mcp", "@factory", 60)
	if meta := p.Metadata(); meta.Kind != "linear" || !slices.Contains(meta.Allowlist, "save_issue") || !slices.Contains(meta.Allowlist, "save_comment") {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if _, err := p.ValidateConfig(json.RawMessage(`{"workspace":"acme"}`), domain.AuthMaterial{}); err == nil {
		t.Fatal("expected missing api_key error")
	}
	cfgRaw, err := p.ValidateConfig(json.RawMessage(`{"workspace":"acme","team_key":"ENG","api_url":"`+srv.URL+`/graphql"}`), domain.AuthMaterial{"api_key": "lin_api_secret"})
	if err != nil {
		t.Fatalf("ValidateConfig err=%v", err)
	}
	probe, err := p.TestConnection(t.Context(), cfgRaw, domain.AuthMaterial{"api_key": "lin_api_secret"})
	if err != nil || !probe.OK || probe.BotID != "usr-bot" {
		t.Fatalf("TestConnection probe=%+v err=%v", probe, err)
	}
	up, err := p.MCPTarget(t.Context(), cfgRaw, staticAuth{"api_key": "lin_api_secret"})
	if err != nil || up.URL != srv.URL+"/mcp" || up.Headers["Authorization"] != "Bearer lin_api_secret" {
		t.Fatalf("MCPTarget up=%+v err=%v", up, err)
	}

	inst := &domain.Instance{ID: "lin-eng", Kind: "linear", Config: cfgRaw}
	events, next, err := p.Poll(t.Context(), inst, staticAuth{"api_key": "lin_api_secret"}, &domain.SyncCursor{Cursor: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)})
	if err != nil || len(events) != 2 || next.Cursor.IsZero() {
		t.Fatalf("Poll events=%d err=%v", len(events), err)
	}
	if events[0].EventType != "mention" || events[0].Target.ItemID != "ENG-1" || events[1].Actor.IsBot != true {
		t.Fatalf("unexpected polled events: %+v", events)
	}

	// Webhook signature + parse.
	whBody := []byte(`{"action":"create","type":"Comment","webhookId":"wh-1","actor":{"id":"u1","name":"Alice"},"data":{"id":"c1","body":"@factory check","updatedAt":"2026-12-03T10:05:00Z","issue":{"identifier":"ENG-9","title":"Fix"},"team":{"key":"ENG"}}}`)
	mac := hmac.New(sha256.New, []byte("wh-sec"))
	_, _ = mac.Write(whBody)
	sig := hex.EncodeToString(mac.Sum(nil))
	if _, whErr := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"webhook_secret": "wh-sec"}, map[string]string{"linear-signature": "bad"}, whBody); whErr == nil {
		t.Fatal("expected invalid signature error")
	}
	whEvents, err := p.ParseWebhook(t.Context(), inst, domain.AuthMaterial{"webhook_secret": "wh-sec"}, map[string]string{"linear-signature": sig}, whBody)
	if err != nil || len(whEvents) != 1 || whEvents[0].EventType != "mention" || whEvents[0].Target.ItemID != "ENG-9" {
		t.Fatalf("ParseWebhook=%+v err=%v", whEvents, err)
	}
	for _, raw := range []string{`{}`, `{"workspace":"a","api_url":"ftp://bad"}`, `{"workspace":"a","mcp_url":"https://other/mcp"}`} {
		if _, err := p.ValidateConfig(json.RawMessage(raw), domain.AuthMaterial{"api_key": "k"}); err == nil {
			t.Fatalf("expected error for %s", raw)
		}
	}
	if _, err := p.MCPTarget(t.Context(), json.RawMessage(`{"workspace":"a","mcp_url":"https://other/mcp"}`), staticAuth{"api_key": "k"}); err == nil {
		t.Fatal("expected stored mcp_url override error")
	}
}
