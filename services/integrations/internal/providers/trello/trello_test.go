package trello

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/config"
	"opensoftwarefactory/integrations/internal/domain"
	"opensoftwarefactory/integrations/internal/transport"
)

type staticAuth domain.AuthMaterial

const (
	testClientID     = "client-1"
	testRefreshToken = "refresh-1"
)

func (s staticAuth) Material(context.Context) (domain.AuthMaterial, error) {
	return domain.AuthMaterial(s), nil
}

func testConfig(base string) *config.Config {
	return &config.Config{
		TrelloMCPURL: base + "/mcp", TrelloRegistrationURL: base + "/register",
		TrelloAuthorizeURL: base + "/authorize", TrelloTokenURL: base + "/token",
		TrelloRedirectURL:        "http://localhost:8082/api/integrations/oauth/trello/callback",
		TrelloPublicClientScopes: "offline_access read:board:trello",
		TrelloScopes:             "offline_access read:board:trello write:board:trello",
	}
}

func TestMetadataAndValidation(t *testing.T) {
	p := New(nil, testConfig("https://trello.example"))
	meta := p.Metadata()
	if p.Kind() != "trello" || meta.DisplayName != "Trello" || len(meta.Allowlist) != 0 || len(meta.Denylist) != 0 ||
		len(meta.ConfigFields) != 1 || meta.ConfigFields[0].Name != "client_id" || len(meta.SecretFields) != 0 {
		t.Fatalf("metadata = %+v", meta)
	}
	if got, err := p.ValidateConfig(json.RawMessage("{}"), nil); err != nil || string(got) != "{}" {
		t.Fatalf("empty config = %s, %v", got, err)
	}
	for _, test := range []struct {
		auth domain.AuthMaterial
		raw  string
	}{
		{nil, "{"},
		{nil, `{"mcp_url":"https://other.invalid"}`},
		{domain.AuthMaterial{"refresh_token": "refresh"}, "{}"},
	} {
		if _, err := p.ValidateConfig(json.RawMessage(test.raw), test.auth); err == nil {
			t.Fatalf("accepted config %s auth %+v", test.raw, test.auth)
		}
	}
}

func TestStartRegistersPublicClientAndBuildsPKCEAuthorization(t *testing.T) {
	var registration map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/register" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&registration); err != nil {
			t.Error(err)
		}
		writeJSON(t, w, map[string]string{"client_id": testClientID, "client_secret": "ignored-for-public-client"})
	}))
	t.Cleanup(server.Close)
	p := New(transport.NewClient(server.Client(), 5*time.Second, 1<<20), testConfig(server.URL))
	rawURL, clientID, err := p.Start(t.Context(), json.RawMessage("{}"), "state-value", "challenge-value")
	if err != nil || clientID != testClientID {
		t.Fatalf("Start = %q, %q, %v", rawURL, clientID, err)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if parsed.Path != "/authorize" || query.Get("scope") != p.cfg.TrelloScopes || query.Get("state") != "state-value" || query.Get("code_challenge") != "challenge-value" ||
		query.Get("code_challenge_method") != "S256" || query.Get("resource") != server.URL+"/mcp" {
		t.Fatalf("authorize URL = %s", rawURL)
	}
	if registration["token_endpoint_auth_method"] != "none" || registration["scope"] != p.cfg.TrelloScopes ||
		!containsString(registration["grant_types"], "refresh_token") {
		t.Fatalf("registration = %+v", registration)
	}
	for _, values := range [][2]string{{"", "challenge"}, {"state", ""}} {
		if _, _, err := p.Start(t.Context(), json.RawMessage("{}"), values[0], values[1]); err == nil {
			t.Fatalf("accepted state/challenge %q", values)
		}
	}
}

func TestExchangeRefreshAndMCPProxy(t *testing.T) {
	var forms []url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			form, err := url.ParseQuery(string(body))
			if err != nil {
				t.Error(err)
			}
			forms = append(forms, form)
			if form.Get("grant_type") == "authorization_code" {
				writeJSON(t, w, map[string]any{"access_token": "access-1", "refresh_token": testRefreshToken, "expires_in": 3600, "token_type": "Bearer", "scope": "read"})
			} else {
				writeJSON(t, w, map[string]any{"access_token": "access-2", "expires_in": 1800, "token_type": "Bearer", "scope": "read"})
			}
		case "/mcp":
			if r.Header.Get("Authorization") != "Bearer access-2" && r.Header.Get("Authorization") != "Bearer wrong-product" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var request map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			var method string
			if err := json.Unmarshal(request["method"], &method); err != nil {
				t.Error(err)
			}
			switch method {
			case "initialize":
				writeRPC(t, w, request["id"], `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}`)
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				if r.Header.Get("Authorization") == "Bearer wrong-product" {
					writeRPC(t, w, request["id"], `{"tools":[{"name":"getJiraIssue"},{"name":"search"}]}`)
					return
				}
				writeRPC(t, w, request["id"], `{"tools":[{"name":"list_boards","description":"Lists boards","inputSchema":{"type":"object"}}]}`)
			default:
				t.Fatalf("unexpected method %s", method)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	p := New(transport.NewClient(server.Client(), 5*time.Second, 1<<20), testConfig(server.URL))
	material, err := p.Exchange(t.Context(), testClientID, "code-secret", "verifier-secret")
	if err != nil || material["access_token"] != "access-1" || material["refresh_token"] != testRefreshToken || material["client_id"] != testClientID {
		t.Fatalf("Exchange = %+v, %v", material, err)
	}
	if forms[0].Get("code") != "code-secret" || forms[0].Get("code_verifier") != "verifier-secret" ||
		forms[0].Get("resource") != server.URL+"/mcp" {
		t.Fatalf("exchange form = %v", forms[0])
	}
	refreshed, err := p.Refresh(t.Context(), material)
	if err != nil || refreshed["access_token"] != "access-2" || refreshed["refresh_token"] != testRefreshToken {
		t.Fatalf("Refresh = %+v, %v", refreshed, err)
	}
	if forms[1].Get("refresh_token") != testRefreshToken || forms[1].Get("client_id") != testClientID {
		t.Fatalf("refresh form = %v", forms[1])
	}
	target, err := p.MCPTarget(t.Context(), json.RawMessage("{}"), staticAuth(refreshed))
	if err != nil || target.URL != server.URL+"/mcp" || target.Headers["Authorization"] != "Bearer access-2" {
		t.Fatalf("MCPTarget = %+v, %v", target, err)
	}
	wrong, wrongErr := p.TestConnection(t.Context(), json.RawMessage("{}"), domain.AuthMaterial{"access_token": "wrong-product"})
	if wrongErr == nil || wrong.OK || !strings.Contains(wrongErr.Error(), "Trello") {
		t.Fatalf("unrelated catalog accepted: %+v %v", wrong, wrongErr)
	}
	result, err := p.TestConnection(t.Context(), json.RawMessage("{}"), refreshed)
	if err != nil || !result.OK || !strings.Contains(result.Detail, "1 MCP tools") {
		t.Fatalf("TestConnection = %+v, %v", result, err)
	}
}

func TestOAuthAndTargetFailures(t *testing.T) {
	p := New(transport.NewClient(http.DefaultClient, time.Second, 1<<20), testConfig("http://127.0.0.1:1"))
	for _, input := range [][3]string{{"", "code", "verifier"}, {"client", "", "verifier"}, {"client", "code", ""}} {
		if _, err := p.Exchange(t.Context(), input[0], input[1], input[2]); err == nil {
			t.Fatalf("accepted exchange input %q", input)
		}
	}
	if _, err := p.Refresh(t.Context(), domain.AuthMaterial{}); err == nil {
		t.Fatal("accepted refresh without tokens")
	}
	if _, err := p.MCPTarget(t.Context(), json.RawMessage("{}"), staticAuth{}); err == nil {
		t.Fatal("accepted target without access token")
	}
	if result, err := p.TestConnection(t.Context(), json.RawMessage("{}"), nil); err == nil ||
		result.OK || !strings.Contains(err.Error(), "authorization is incomplete") {
		t.Fatalf("unauthorized test = %+v, %v", result, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "rejected code-secret verifier-secret")
	}))
	t.Cleanup(server.Close)
	p = New(transport.NewClient(server.Client(), time.Second, 1<<20), testConfig(server.URL))
	if _, err := p.Exchange(t.Context(), testClientID, "code-secret", "verifier-secret"); err == nil ||
		strings.Contains(err.Error(), "code-secret") || strings.Contains(err.Error(), "verifier-secret") {
		t.Fatalf("secret-bearing token error = %v", err)
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Error(err)
	}
}

func writeRPC(t *testing.T, w http.ResponseWriter, id json.RawMessage, result string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if _, err := fmt.Fprintf(w, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}", id, result); err != nil {
		t.Error(err)
	}
}

func containsString(value any, want string) bool {
	values, ok := value.([]any)
	if !ok {
		return false
	}
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestPublicClientTemplate(t *testing.T) {
	cfg := testConfig("https://auth.atlassian.com")
	p := New(nil, cfg)
	template := cfg.TrelloAuthorizeURL + "?client_id=client-1&redirect_uri=" + url.QueryEscape(cfg.TrelloRedirectURL) + "&scope=write%3Aenterprise%3Atrello&code_challenge=PKCE_CODE_CHALLENGE&state=stale"
	for _, input := range []string{testClientID, template} {
		raw, err := p.ValidateConfig(json.RawMessage(fmt.Sprintf(`{"client_id":%q}`, input)), nil)
		if err != nil || string(raw) != `{"client_id":"client-1"}` {
			t.Fatalf("invalid normalization: %s %v", raw, err)
		}
		target, id, err := p.Start(t.Context(), raw, "new-state", "fresh")
		if err != nil || id != testClientID {
			t.Fatalf("registered client: %v", err)
		}
		u, err := url.Parse(target)
		if err != nil || u.Query().Get("scope") != cfg.TrelloPublicClientScopes || u.Query().Get("code_challenge") != "fresh" || u.Query().Get("state") != "new-state" {
			t.Fatal("did not rebuild consent request")
		}
	}
	for _, bad := range []string{strings.Replace(template, "auth.atlassian.com", "untrusted.example", 1), strings.Replace(template, "8082", "8090", 1), template + "&client_secret=no", template + "&client_id=other"} {
		if _, err := p.ValidateConfig(json.RawMessage(fmt.Sprintf(`{"client_id":%q}`, bad)), nil); err == nil {
			t.Fatal("invalid OAuth URL accepted")
		}
	}
}
