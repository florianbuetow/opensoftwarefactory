package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	githubAPIVersion = "2022-11-28"
	githubMediaType  = "application/vnd.github+json"
)

type cachedInstallationToken struct {
	expiresAt time.Time
	token     string
}

type githubAppConfig struct {
	apiTimeout          time.Duration
	refreshSkew         time.Duration
	jwtClockSkew        time.Duration
	jwtTTL              time.Duration
	tokenDefaultTTL     time.Duration
	maxAPIResponseBytes int64
}

// githubApp authenticates as a single local Factory GitHub App and mints short-lived
// installation tokens in memory. Private keys and installation tokens are never persisted.
type githubApp struct {
	key                 *rsa.PrivateKey
	http                *http.Client
	now                 func() time.Time
	tokens              map[int64]cachedInstallationToken
	appID               string
	slug                string
	webhookSecret       string
	apiBase             string
	refreshSkew         time.Duration
	jwtClockSkew        time.Duration
	jwtTTL              time.Duration
	tokenDefaultTTL     time.Duration
	maxAPIResponseBytes int64
	mu                  sync.Mutex
}

func loadGitHubAppFromEnv(apiBase string, httpClient *http.Client, now func() time.Time, cfg githubAppConfig) (*githubApp, error) {
	appID := strings.TrimSpace(os.Getenv("GITHUB_APP_ID"))
	slug := strings.TrimSpace(os.Getenv("GITHUB_APP_SLUG"))
	keyPEM := strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY"))
	keyFile := strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY_FILE"))
	webhookSecret := strings.TrimSpace(os.Getenv("GITHUB_WEBHOOK_SECRET"))

	if keyPEM == "" && keyFile != "" {
		data, err := readInDirectory(keyFile)
		if err != nil {
			return nil, fmt.Errorf("reading GITHUB_APP_PRIVATE_KEY_FILE: %w", err)
		}
		keyPEM = strings.TrimSpace(string(data))
	}
	if appID == "" && slug == "" && keyPEM == "" {
		return nil, nil
	}
	if appID == "" || slug == "" || keyPEM == "" {
		return nil, errors.New("GITHUB_APP_ID, GITHUB_APP_SLUG, and GITHUB_APP_PRIVATE_KEY (or GITHUB_APP_PRIVATE_KEY_FILE) must all be set together")
	}
	return newGitHubApp(appID, slug, keyPEM, webhookSecret, apiBase, httpClient, now, cfg)
}

func newGitHubApp(appID, slug, keyPEM, webhookSecret, apiBase string, httpClient *http.Client, now func() time.Time, cfg githubAppConfig) (*githubApp, error) {
	normalizedPEM := strings.ReplaceAll(strings.TrimSpace(keyPEM), `\n`, "\n")
	key, err := parseRSAPrivateKey([]byte(normalizedPEM))
	if err != nil {
		return nil, fmt.Errorf("parsing GitHub App private key: %w", err)
	}
	if cfg.apiTimeout <= 0 {
		return nil, errors.New("github.api_timeout_seconds must be positive")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: cfg.apiTimeout}
	}
	if now == nil {
		now = time.Now
	}
	if cfg.refreshSkew <= 0 {
		return nil, errors.New("github.token_refresh_skew_seconds must be positive")
	}
	if cfg.jwtClockSkew <= 0 {
		return nil, errors.New("github.jwt_clock_skew_seconds must be positive")
	}
	if cfg.jwtTTL <= 0 {
		return nil, errors.New("github.jwt_ttl_seconds must be positive")
	}
	if cfg.tokenDefaultTTL <= 0 {
		return nil, errors.New("github.token_default_ttl_seconds must be positive")
	}
	if cfg.maxAPIResponseBytes <= 0 {
		return nil, errors.New("github.max_api_response_bytes must be positive")
	}
	return &githubApp{
		appID:               strings.TrimSpace(appID),
		slug:                strings.TrimSpace(slug),
		webhookSecret:       strings.TrimSpace(webhookSecret),
		key:                 key,
		apiBase:             strings.TrimRight(apiBase, "/"),
		http:                noRedirectClient(httpClient),
		now:                 now,
		refreshSkew:         cfg.refreshSkew,
		jwtClockSkew:        cfg.jwtClockSkew,
		jwtTTL:              cfg.jwtTTL,
		tokenDefaultTTL:     cfg.tokenDefaultTTL,
		maxAPIResponseBytes: cfg.maxAPIResponseBytes,
		tokens:              map[int64]cachedInstallationToken{},
	}, nil
}

func noRedirectClient(base *http.Client) *http.Client {
	cloned := *base
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}

func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, rest := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("unexpected trailing data after PEM block")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not an RSA key")
	}
	return rsaKey, nil
}

func (a *githubApp) botLogin() string {
	return a.slug + "[bot]"
}

func (a *githubApp) signJWT() (string, error) {
	now := a.now().UTC()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claimsBytes, err := json.Marshal(map[string]any{
		"iat": now.Add(-a.jwtClockSkew).Unix(),
		"exp": now.Add(a.jwtTTL).Unix(),
		"iss": a.appID,
	})
	if err != nil {
		return "", err
	}
	signingInput := header + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (a *githubApp) callWithJWT(ctx context.Context, method, path string, in, out any) error {
	jwt, err := a.signJWT()
	if err != nil {
		return fmt.Errorf("signing GitHub App JWT: %w", err)
	}
	_, err = a.doAPI(ctx, jwt, method, path, in, out)
	return err
}

func (a *githubApp) callInstallation(ctx context.Context, installationID int64, method, path string, in, out any) (int, error) {
	token, err := a.installationToken(ctx, installationID)
	if err != nil {
		return 0, err
	}
	return a.doAPI(ctx, token, method, path, in, out)
}

func (a *githubApp) doAPI(ctx context.Context, bearer, method, path string, in, out any) (status int, err error) {
	var body io.Reader = http.NoBody
	if in != nil {
		encoded, marshalErr := json.Marshal(in)
		if marshalErr != nil {
			return 0, marshalErr
		}
		body = bytes.NewReader(encoded)
	}
	// Target is operator-configured GitHub API base.
	req, err := http.NewRequestWithContext(ctx, method, a.apiBase+path, body)
	if err != nil {
		return 0, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Accept", githubMediaType)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, errors.New("GitHub is not reachable")
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, a.maxAPIResponseBytes))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode/100 != 2 {
		var failure struct {
			Message string `json:"message"`
		}
		var msg string
		if unmarshalErr := json.Unmarshal(data, &failure); unmarshalErr == nil {
			msg = scrubSecret(failure.Message, bearer)
		} else {
			msg = scrubSecret(strings.TrimSpace(string(data)), bearer)
		}
		if msg == "" {
			msg = resp.Status
		}
		return resp.StatusCode, fmt.Errorf("GitHub answered %s: %s", resp.Status, msg)
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

func (a *githubApp) installationToken(ctx context.Context, installationID int64) (string, error) {
	if installationID <= 0 {
		return "", errors.New("github installation id must be positive")
	}
	a.mu.Lock()
	cached, ok := a.tokens[installationID]
	now := a.now()
	if ok && cached.token != "" && now.Add(a.refreshSkew).Before(cached.expiresAt) {
		a.mu.Unlock()
		return cached.token, nil
	}
	a.mu.Unlock()

	var resp struct {
		ExpiresAt time.Time `json:"expires_at"`
		Token     string    `json:"token"`
	}
	if err := a.callWithJWT(ctx, http.MethodPost, "/app/installations/"+strconv.FormatInt(installationID, 10)+"/access_tokens", nil, &resp); err != nil {
		return "", fmt.Errorf("minting GitHub installation token: %w", err)
	}
	if strings.TrimSpace(resp.Token) == "" {
		return "", errors.New("GitHub returned an empty installation token")
	}
	expiresAt := resp.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = a.now().Add(a.tokenDefaultTTL)
	}
	a.mu.Lock()
	a.tokens[installationID] = cachedInstallationToken{token: resp.Token, expiresAt: expiresAt}
	a.mu.Unlock()
	return resp.Token, nil
}

func (a *githubApp) verifyInstallation(ctx context.Context, installationID int64) (string, error) {
	if installationID <= 0 {
		return "", errors.New("installation_id must be a positive integer")
	}
	var inst struct {
		Account struct {
			Login string `json:"login"`
		} `json:"account"`
		ID int64 `json:"id"`
	}
	if err := a.callWithJWT(ctx, http.MethodGet, "/app/installations/"+strconv.FormatInt(installationID, 10), nil, &inst); err != nil {
		return "", err
	}
	return inst.Account.Login, nil
}

func (a *githubApp) verifyWebhookSignature(payload []byte, header string) bool {
	if a == nil || a.webhookSecret == "" {
		return false
	}
	sigHex, ok := strings.CutPrefix(strings.TrimSpace(header), "sha256=")
	if !ok || sigHex == "" {
		return false
	}
	got, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(a.webhookSecret))
	if _, err := mac.Write(payload); err != nil {
		return false
	}
	want := mac.Sum(nil)
	return hmac.Equal(got, want)
}

func scrubSecret(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, "***")
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + secret))
		text = strings.ReplaceAll(text, basic, "***")
	}
	return text
}
