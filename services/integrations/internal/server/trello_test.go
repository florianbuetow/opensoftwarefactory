package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/integrations/internal/config"
	"opensoftwarefactory/integrations/internal/oauth"
	"opensoftwarefactory/integrations/internal/providers"
	"opensoftwarefactory/integrations/internal/providers/trello"
	"opensoftwarefactory/integrations/internal/transport"
)

func TestTrelloConsent(t *testing.T) {
	var challenge string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/register":
			writeJSON(w, http.StatusCreated, map[string]string{"client_id": "test-client"})
		case "/token":
			if digest(r.FormValue("code_verifier")) != challenge || r.FormValue("code") != "one-time" {
				t.Error("wrong PKCE verifier or code")
				w.WriteHeader(400)
				return
			}
			writeJSON(w, 200, map[string]any{"access_token": "access-value", "refresh_token": "refresh-value", "expires_in": 3600, "token_type": "Bearer"})
		default:
			t.Error("unexpected request")
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	cfg := &config.Config{TrelloMCPURL: upstream.URL + "/mcp", TrelloConsent: time.Minute, TrelloRegistrationURL: upstream.URL + "/register", TrelloAuthorizeURL: upstream.URL + "/authorize", TrelloTokenURL: upstream.URL + "/token", TrelloRedirectURL: "http://localhost:8082/api/integrations/trello/callback", TrelloScopes: "offline_access", MaxBodyBytes: 1 << 20}
	tc := transport.NewClient(upstream.Client(), time.Second, 1<<20)
	reg := providers.NewRegistry()
	reg.Register(trello.New(tc, cfg))
	secrets := newMemSecrets()
	mgr := oauth.NewManager(secrets, SecretName, time.Minute)
	s := New(cfg, reg, newMemBlobs(), secrets, mgr, nil, tc, nil)
	h := s.Handler()
	const path = "/api/instances/cards"
	const callback = "/api/trello/callback"
	if got := req(h, "POST", "/api/instances", `{"kind":"trello","id":"cards","name":"Board","secrets":{"access_token":"injected"}}`); got.Code != 422 {
		t.Fatal(got.Code)
	}
	created := req(h, "POST", "/api/instances", `{"kind":"trello","id":"cards","name":"Board"}`)
	if created.Code != 201 || strings.Contains(created.Body.String(), `"intake_enabled":true`) {
		t.Fatal(created.Body.String())
	}
	if got := req(h, "GET", callback, ""); got.Code != 400 {
		t.Fatal(got.Code)
	}
	if got := req(h, "POST", "/api/instances/missing/authorize", ""); got.Code != 404 {
		t.Fatal(got.Code)
	}
	begin := req(h, "POST", path+"/authorize", "")
	if begin.Code != 200 {
		t.Fatal(begin.Body.String())
	}
	var started struct {
		URL     string  `json:"url"`
		Consent consent `json:"consent"`
	}
	if decodeErr := json.Unmarshal(begin.Body.Bytes(), &started); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	redirect, err := url.Parse(started.URL)
	if err != nil {
		t.Fatal(err)
	}
	challenge = redirect.Query().Get("code_challenge")
	state := redirect.Query().Get("state")
	if challenge == "" || state == "" || started.Consent.Verifier == "" || strings.Contains(started.URL, started.Consent.Verifier) {
		t.Fatal("invalid PKCE request")
	}
	returning := req(h, "GET", callback+"?state="+state+"&code=one-time", "")
	if returning.Code != 303 || !strings.HasPrefix(returning.Header().Get("Location"), "/#connectors/trello?") {
		t.Fatal("callback failed")
	}
	finish := func(cs, code string, want int) {
		t.Helper()
		body, marshalErr := json.Marshal(map[string]any{"consent": started.Consent, "state": cs, "code": code})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		r := httptest.NewRequest("POST", callback, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), "value") {
			t.Fatalf("callback %d %s", w.Code, w.Body.String())
		}
	}
	finish("wrong", "one-time", 400)
	finish(state, "", 400)
	finish(state, "one-time", 204)
	mat, err := secrets.Secret(t.Context(), SecretName("cards"))
	if err != nil || mat["access_token"] != "access-value" || mat["refresh_token"] != "refresh-value" {
		t.Fatal("credentials were not persisted")
	}
	public := req(h, "GET", path, "")
	if strings.Contains(public.Body.String(), "value") {
		t.Fatal("leaked credential")
	}
	var saved struct {
		Revision string `json:"revision"`
	}
	if err = json.Unmarshal(public.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if got := req(h, "PUT", path, `{"name":"Edited","kind":"trello","revision":"`+saved.Revision+`"}`); got.Code != 200 {
		t.Fatal(got.Body.String())
	}
	finish(state, "one-time", 409)
	s.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	finish(state, "one-time", 400)
}
