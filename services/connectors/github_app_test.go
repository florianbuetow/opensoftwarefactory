package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func generateTestRSAPEM(t *testing.T) (string, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return string(block), &key.PublicKey
}

const testClaimsPullsPath = "/repos/acme/claims/pulls"

type fakeGitHubAppServer struct {
	t              *testing.T
	pub            *rsa.PublicKey
	srv            *httptest.Server
	now            func() time.Time
	currentToken   string
	uploadAuths    []string
	apiAuths       []string
	pullsOpened    []map[string]any
	mintCount      int
	mu             sync.Mutex
	repoPush       bool
	repoPull       bool
	failAPI        bool
	failUploadPack bool
	badContentType bool
	badPktLine     bool
	redirectGit    bool
	missingBranch  bool
	invalidInstall bool
}

func newFakeGitHubAppServer(t *testing.T, pub *rsa.PublicKey) *fakeGitHubAppServer {
	t.Helper()
	s := &fakeGitHubAppServer{
		t:            t,
		pub:          pub,
		repoPush:     true,
		repoPull:     true,
		currentToken: "ghs_test_install_token_1",
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (f *fakeGitHubAppServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/info/refs") {
		f.uploadAuths = append(f.uploadAuths, r.Header.Get("Authorization"))
		if f.redirectGit {
			http.Redirect(w, r, f.srv.URL+"/elsewhere", http.StatusFound)
			return
		}
		if f.failUploadPack {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.badContentType {
			w.Header().Set("Content-Type", "text/plain")
		} else {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		}
		if f.badPktLine {
			_, _ = w.Write([]byte("not-a-pkt-line"))
			return
		}
		pkt := "# service=git-upload-pack\n"
		_, _ = fmt.Fprintf(w, "%04x%s0000", len(pkt)+4, pkt)
		return
	}

	auth := r.Header.Get("Authorization")
	f.apiAuths = append(f.apiAuths, auth)
	if f.failAPI {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/app/installations/42":
		if f.invalidInstall {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "account": map[string]any{"login": "acme"}})
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
		f.mintCount++
		f.currentToken = fmt.Sprintf("ghs_test_install_token_%d", f.mintCount)
		now := time.Now().UTC()
		if f.now != nil {
			now = f.now().UTC()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      f.currentToken,
			"expires_at": now.Add(time.Hour).Format(time.RFC3339),
		})
	case r.Method == http.MethodGet && r.URL.Path == "/installation/repositories":
		if auth != "Bearer "+f.currentToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"repositories": []map[string]any{{
				"id": 9001, "name": "claims", "full_name": "acme/claims",
				"default_branch": "main", "private": true,
				"permissions": map[string]bool{"pull": f.repoPull, "push": f.repoPush},
			}},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/claims":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 9001, "name": "claims", "full_name": "acme/claims",
			"default_branch": "main", "private": true,
			"permissions": map[string]bool{"pull": f.repoPull, "push": f.repoPush},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/claims/branches/main":
		if f.missingBranch {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "main"})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/octo/pub":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 777, "name": "pub", "full_name": "octo/pub",
			"default_branch": "main", "private": false,
			"permissions": map[string]bool{"pull": true, "push": false},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/octo/pub/branches/main":
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "main"})
	case r.Method == http.MethodPost && r.URL.Path == testClaimsPullsPath:
		if auth != "Bearer "+f.currentToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		f.pullsOpened = append(f.pullsOpened, body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": 12, "html_url": "https://github.com/acme/claims/pull/12", "state": "open",
		})
	default:
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
	}
}

func TestGitHubAppJWTAndTokenRefresh(t *testing.T) {
	pemStr, pub := generateTestRSAPEM(t)
	hub := newFakeGitHubAppServer(t, pub)
	now := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	app, err := newGitHubApp("12345", "factory-bot", pemStr, "whsec", hub.srv.URL, hub.srv.Client(), func() time.Time { return now }, testGitHubAppConfig)
	if err != nil {
		t.Fatal(err)
	}
	if app.botLogin() != "factory-bot[bot]" {
		t.Fatalf("botLogin = %q", app.botLogin())
	}
	tok1, err := app.installationToken(context.Background(), 42)
	if err != nil || tok1 != "ghs_test_install_token_1" {
		t.Fatalf("tok1=%q err=%v", tok1, err)
	}
	// Cached token is reused before skew window.
	tok2, err := app.installationToken(context.Background(), 42)
	if err != nil || tok2 != tok1 || hub.mintCount != 1 {
		t.Fatalf("tok2=%q mintCount=%d err=%v", tok2, hub.mintCount, err)
	}
	// Verify JWT was actually signed with RS256 and verifies with pub.
	jwtHeader := strings.TrimPrefix(hub.apiAuths[0], "Bearer ")
	parts := strings.Split(jwtHeader, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt parts=%d", len(parts))
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	if verifyErr := rsa.VerifyPKCS1v15(pub, 5 /* crypto.SHA256 */, digest[:], sig); verifyErr != nil {
		t.Fatalf("JWT signature verification failed: %v", verifyErr)
	}

	// Advancing clock into refresh skew forces a fresh installation token.
	now = time.Now().UTC().Add(56 * time.Minute)
	tok3, err := app.installationToken(context.Background(), 42)
	if err != nil || tok3 != "ghs_test_install_token_2" || hub.mintCount != 2 {
		t.Fatalf("tok3=%q mintCount=%d err=%v", tok3, hub.mintCount, err)
	}

	// Webhook HMAC check.
	payload := []byte(`{"action":"opened"}`)
	mac := hmac.New(sha256.New, []byte("whsec"))
	_, _ = mac.Write(payload)
	sigHex := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !app.verifyWebhookSignature(payload, sigHex) {
		t.Fatal("valid webhook signature rejected")
	}
	if app.verifyWebhookSignature(payload, "sha256=deadbeef") || app.verifyWebhookSignature(payload, "") {
		t.Fatal("invalid webhook signature accepted")
	}
}

func TestCanonicalGitHubURLValidation(t *testing.T) {
	canonical, owner, repo, err := canonicalGitHubURL("https://github.com/Acme/Claims")
	if err != nil || canonical != "https://github.com/Acme/Claims.git" || owner != "Acme" || repo != "Claims" {
		t.Fatalf("got %q %q %q err=%v", canonical, owner, repo, err)
	}
	for _, bad := range []string{
		"", "http://github.com/a/b", "https://gitlab.com/a/b",
		"https://user:pass@github.com/a/b", "https://github.com/a/b?foo=bar",
		"https://github.com/a/b#frag", "https://github.com:8443/a/b",
		"https://github.com/only-owner", "https://github.com/../b",
	} {
		if _, _, _, err := canonicalGitHubURL(bad); err == nil {
			t.Fatalf("accepted invalid URL %q", bad)
		}
	}
}

func TestGitHubAppCallbackSelectDevPodAndDelete(t *testing.T) {
	w := newWorld(t)
	pemStr, pub := generateTestRSAPEM(t)
	hub := newFakeGitHubAppServer(t, pub)
	hub.now = w.s.now
	app, err := newGitHubApp("12345", "factory-bot", pemStr, "", hub.srv.URL, hub.srv.Client(), w.s.now, testGitHubAppConfig)
	if err != nil {
		t.Fatal(err)
	}
	w.s.githubApp = app
	w.s.githubAPI = hub.srv.URL
	w.s.githubGitBase = hub.srv.URL
	w.s.githubWebURL = "https://github.com"

	// Status reports configured.
	st, body := w.call("GET", "/api/git/github/status", nil)
	if st != 200 || body["configured"] != true || body["slug"] != "factory-bot" {
		t.Fatalf("status=%d body=%v", st, body)
	}

	// Start flow issues state URL and browser-binding cookie.
	req := httptest.NewRequest(http.MethodPost, "/api/git/github/app/start", http.NoBody)
	rec := httptest.NewRecorder()
	w.handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("start code=%d body=%s", rec.Code, rec.Body.String())
	}
	var startOut map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &startOut)
	parsed, _ := url.Parse(startOut["url"])
	state := parsed.Query().Get("state")
	cookies := rec.Result().Cookies()
	if state == "" || len(cookies) != 1 || !cookies[0].HttpOnly {
		t.Fatalf("url=%q cookies=%+v", startOut["url"], cookies)
	}

	// Reject missing cookie, wrong state, and mismatched cookie.
	for _, tc := range []struct {
		cookie *http.Cookie
		name   string
		query  string
	}{
		{nil, "missing cookie", "?state=" + state + "&installation_id=42"},
		{cookies[0], "wrong state", "?state=wrong&installation_id=42"},
		{&http.Cookie{Name: githubStateCookieName, Value: "other"}, "wrong cookie", "?state=" + state + "&installation_id=42"},
	} {
		cbReq := httptest.NewRequest(http.MethodGet, "/api/git/github/app/callback"+tc.query, http.NoBody)
		cbReq.Header.Set("Accept", "application/json")
		if tc.cookie != nil {
			cbReq.AddCookie(tc.cookie)
		}
		cbRec := httptest.NewRecorder()
		w.handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code < 400 {
			t.Fatalf("%s unexpectedly succeeded: %d", tc.name, cbRec.Code)
		}
	}
	// Note: wrong-cookie consumed the intent! Start a fresh intent for valid callback + reuse test.
	rec2 := httptest.NewRecorder()
	w.handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/git/github/app/start", http.NoBody))
	_ = json.Unmarshal(rec2.Body.Bytes(), &startOut)
	parsed2, _ := url.Parse(startOut["url"])
	state2 := parsed2.Query().Get("state")
	cookie2 := rec2.Result().Cookies()[0]

	// Valid callback redirects to #connectors?github_installation_id=42, and cannot be reused.
	okReq := httptest.NewRequest(http.MethodGet, "/api/git/github/app/callback?state="+state2+"&installation_id=42", http.NoBody)
	okReq.AddCookie(cookie2)
	okRec := httptest.NewRecorder()
	w.handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusSeeOther || okRec.Header().Get("Location") != "/#connectors?github_installation_id=42" {
		t.Fatalf("callback=%d loc=%q", okRec.Code, okRec.Header().Get("Location"))
	}
	reuseReq := httptest.NewRequest(http.MethodGet, "/api/git/github/app/callback?state="+state2+"&installation_id=42", http.NoBody)
	reuseReq.Header.Set("Accept", "application/json")
	reuseReq.AddCookie(cookie2)
	reuseRec := httptest.NewRecorder()
	w.handler.ServeHTTP(reuseRec, reuseReq)
	if reuseRec.Code != 400 {
		t.Fatalf("reused state status=%d", reuseRec.Code)
	}

	// List granted repos.
	st, listing := w.call("GET", "/api/git/github/installations/42/repositories", nil)
	if st != 200 || listing["account"] != "acme" {
		t.Fatalf("listing=%d %v", st, listing)
	}

	// Select fails immediate upload-pack test -> nothing saved.
	hub.failUploadPack = true
	st, _ = w.call("POST", "/api/git/github/app/select", map[string]any{
		"name": "claims", "installation_id": 42, "full_name": "acme/claims",
	})
	if st != 422 {
		t.Fatalf("expected 422 on failed upload-pack, got %d", st)
	}
	if repos := w.list("/api/git/repositories"); len(repos) != 0 {
		t.Fatalf("repo saved after failed probe: %v", repos)
	}
	hub.failUploadPack = false

	// Select succeeds -> saves App-backed repo with approve_publish=false and no Secret.
	st, selected := w.call("POST", "/api/git/github/app/select", map[string]any{
		"name": "claims", "installation_id": 42, "full_name": "acme/claims",
	})
	if st != 200 || selected["credential"] != "read-write" || selected["approve_publish"] != false || selected["github_installation_id"] != 42.0 {
		t.Fatalf("select=%d %v", st, selected)
	}
	if len(w.kube.names(w.kube.secrets)) != 0 {
		t.Fatalf("legacy secret created for App-backed repo: %v", w.kube.names(w.kube.secrets))
	}

	// Create dev pod: skips credential Secret mount and passes operation-scoped token to /clone.
	podID := w.devpod(map[string]any{"repository": "claims", "source_branch": "main", "work_branch": "agent/fix-1", "run": "run-1"})
	podJSON, _ := json.Marshal(w.kube.pods["devpod-"+podID])
	if strings.Contains(string(podJSON), `"credential"`) || strings.Contains(string(podJSON), "ghs_test_install_token") {
		t.Fatalf("pod spec leaked credential: %s", podJSON)
	}
	if w.pod.bodies["/clone"]["token"] != hub.currentToken {
		t.Fatalf("/clone did not receive operation token: %v", w.pod.bodies["/clone"])
	}

	// Simulate prior installation token expiry -> push & PR rotate and succeed.
	w.advance(58 * time.Minute)
	if ok, _, msg := w.tool(podID, "run-1", builder, "push_branch", nil); !ok {
		t.Fatalf("push_branch failed after expiry: %s", msg)
	}
	if hub.mintCount < 2 || w.pod.bodies["/push"]["token"] != hub.currentToken {
		t.Fatalf("push did not mint/send rotated token: mintCount=%d push=%v", hub.mintCount, w.pod.bodies["/push"])
	}
	if ok, _, msg := w.tool(podID, "run-1", builder, "create_pull_request", map[string]any{"title": "Fix", "body": "Body"}); !ok {
		t.Fatalf("create_pull_request failed: %s", msg)
	}
	if len(hub.pullsOpened) != 1 {
		t.Fatalf("expected 1 PR opened, got %d", len(hub.pullsOpened))
	}
	if strings.Contains(w.blobs.all(), "ghs_test_install_token") {
		t.Fatalf("installation token leaked into blobstore: %s", w.blobs.all())
	}

	// Delete blocked while pod holds repo, succeeds after pod destroyed.
	if st, _ = w.call("DELETE", "/api/git/repositories/claims", nil); st != 409 {
		t.Fatalf("expected 409 while pod exists, got %d", st)
	}
	if st, _ = w.call("DELETE", "/api/devpods/"+podID, nil); st != 204 {
		t.Fatalf("delete pod=%d", st)
	}
	if st, _ = w.call("DELETE", "/api/git/repositories/claims", nil); st != 204 {
		t.Fatalf("delete repo=%d", st)
	}
}

func TestImportPublicGitHubRepo(t *testing.T) {
	w := newWorld(t)
	_, pub := generateTestRSAPEM(t)
	hub := newFakeGitHubAppServer(t, pub)
	w.s.githubAPI = hub.srv.URL
	w.s.githubGitBase = hub.srv.URL

	// Private/failing repo is rejected before saving.
	hub.failAPI = true
	st, _ := w.call("POST", "/api/git/github/public", map[string]any{
		"name": "pub", "url": "https://github.com/octo/pub",
	})
	if st != 422 || len(w.list("/api/git/repositories")) != 0 {
		t.Fatalf("failed public import=%d repos=%v", st, w.list("/api/git/repositories"))
	}
	hub.failAPI = false

	// Redirecting Git probe is rejected.
	hub.redirectGit = true
	st, _ = w.call("POST", "/api/git/github/public", map[string]any{
		"name": "pub", "url": "https://github.com/octo/pub",
	})
	if st != 422 {
		t.Fatalf("redirecting git probe status=%d", st)
	}
	hub.redirectGit = false

	// Successful public import.
	st, out := w.call("POST", "/api/git/github/public", map[string]any{
		"name": "pub", "url": "https://github.com/octo/pub",
	})
	if st != 200 || out["url"] != "https://github.com/octo/pub.git" || out["credential"] != "none" || out["approve_publish"] != false {
		t.Fatalf("public import=%d %v", st, out)
	}

	// Read-only PR checkout devpod allows work_branch == source_branch, passes pr_number & read_only to /clone, and blocks push/PR tools.
	podID := w.devpod(map[string]any{
		"repository": "pub", "source_branch": "main", "work_branch": "main",
		"read_only": true, "pr_number": 22, "run": "run-ro",
	})
	if w.pod.bodies["/clone"]["read_only"] != true || w.pod.bodies["/clone"]["pr_number"] != 22.0 {
		t.Fatalf("/clone did not receive read_only/pr_number: %v", w.pod.bodies["/clone"])
	}
	if ok, _, msg := w.tool(podID, "run-ro", builder, "push_branch", nil); ok || !strings.Contains(msg, "read-only") {
		t.Fatalf("expected read-only refusal on push_branch, got ok=%v msg=%q", ok, msg)
	}
	if ok, _, msg := w.tool(podID, "run-ro", builder, "create_pull_request", map[string]any{"title": "T", "body": "B"}); ok || !strings.Contains(msg, "read-only") {
		t.Fatalf("expected read-only refusal on create_pull_request, got ok=%v msg=%q", ok, msg)
	}
	if ok, _, msg := w.tool(podID, "run-ro", builder, "update_pull_request", map[string]any{"title": "T"}); ok || !strings.Contains(msg, "read-only") {
		t.Fatalf("expected read-only refusal on update_pull_request, got ok=%v msg=%q", ok, msg)
	}

	// Probe error variants & duplicate name (409) & bad input (400).
	if st, _ = w.call("POST", "/api/git/github/public", map[string]any{"name": "pub", "url": "https://github.com/octo/pub"}); st != 409 {
		t.Fatalf("duplicate public repo=%d", st)
	}
	if st, _ = w.call("POST", "/api/git/github/public", map[string]any{"name": "bad2", "url": "http://github.com/octo/pub"}); st != 400 {
		t.Fatalf("invalid public url=%d", st)
	}
	hub.badContentType = true
	if st, _ = w.call("POST", "/api/git/github/public", map[string]any{"name": "pub2", "url": "https://github.com/octo/pub"}); st != 422 {
		t.Fatalf("bad content-type=%d", st)
	}
	hub.badContentType = false
	hub.badPktLine = true
	if st, _ = w.call("POST", "/api/git/github/public", map[string]any{"name": "pub3", "url": "https://github.com/octo/pub"}); st != 422 {
		t.Fatalf("bad pkt-line=%d", st)
	}
}

func TestLoadGitHubAppFromEnvAndValidation(t *testing.T) {
	t.Setenv("GITHUB_APP_ID", "")
	t.Setenv("GITHUB_APP_SLUG", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY_FILE", "")
	app, err := loadGitHubAppFromEnv("https://api.github.com", nil, nil, testGitHubAppConfig)
	if err != nil || app != nil {
		t.Fatalf("empty env returned app=%v err=%v", app, err)
	}

	t.Setenv("GITHUB_APP_ID", "123")
	if _, loadErr := loadGitHubAppFromEnv("https://api.github.com", nil, nil, testGitHubAppConfig); loadErr == nil {
		t.Fatal("partial env accepted")
	}

	pemStr, _ := generateTestRSAPEM(t)
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	if writeErr := os.WriteFile(keyPath, []byte(pemStr), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	t.Setenv("GITHUB_APP_SLUG", "factory-bot")
	t.Setenv("GITHUB_APP_PRIVATE_KEY_FILE", keyPath)
	t.Setenv("GITHUB_WEBHOOK_SECRET", "whsec")
	app, err = loadGitHubAppFromEnv("https://api.github.com", nil, nil, testGitHubAppConfig)
	if err != nil || app == nil || app.botLogin() != "factory-bot[bot]" {
		t.Fatalf("key file env failed: app=%v err=%v", app, err)
	}

	badCfg := testGitHubAppConfig
	badCfg.refreshSkew = 0
	if _, skewErr := newGitHubApp("1", "s", pemStr, "", "https://api.github.com", nil, nil, badCfg); skewErr == nil {
		t.Fatal("zero refreshSkew accepted")
	}
}

func TestGitHubUnconfiguredEndpointsReturnCleanStatuses(t *testing.T) {
	w := newWorld(t)
	if st, body := w.call("GET", "/api/git/github/status", nil); st != 200 || body["configured"] != false {
		t.Fatalf("unconfigured status=%d %v", st, body)
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, "/api/git/github/app/start", 422},
		{http.MethodGet, "/api/git/github/installations/42/repositories", 422},
		{http.MethodPost, "/api/git/github/app/select", 422},
		{http.MethodPost, "/api/github/mcp/claims", 422},
		{http.MethodPost, "/api/github/webhook", 403},
	} {
		if st, _ := w.call(tc.method, tc.path, nil); st != tc.want {
			t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, st, tc.want)
		}
	}
}
