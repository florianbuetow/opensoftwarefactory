package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	githubStateCookieName = "factory_github_state"
	schemeHTTP            = "http"
	schemeHTTPS           = "https"
)

var githubSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

type githubInstallIntent struct {
	expiresAt  time.Time
	cookieHash [32]byte
}

type githubRepoMeta struct {
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	ID            int64  `json:"id"`
	Permissions   struct {
		Pull  bool `json:"pull"`
		Push  bool `json:"push"`
		Admin bool `json:"admin"`
	} `json:"permissions"`
	Private bool `json:"private"`
}

func canonicalGitHubURL(raw string) (canonical, owner, repo string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return "", "", "", errors.New("url must be an https://github.com/owner/repo URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", "", errors.New("url is not a valid GitHub URL")
	}
	if u.Scheme != schemeHTTPS || !strings.EqualFold(u.Hostname(), "github.com") {
		return "", "", "", errors.New("url must use https://github.com")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", "", errors.New("url must not include credentials, query parameters, or fragments")
	}
	if port := u.Port(); port != "" && port != "443" {
		return "", "", "", errors.New("url must not specify a nonstandard port")
	}
	cleaned := strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/")
	parts := strings.Split(cleaned, "/")
	if len(parts) != 2 || !validGitHubSegment(parts[0]) || !validGitHubSegment(parts[1]) {
		return "", "", "", errors.New("url must be like https://github.com/owner/repo")
	}
	owner, repo = parts[0], parts[1]
	return "https://github.com/" + owner + "/" + repo + ".git", owner, repo, nil
}

func validGitHubSegment(part string) bool {
	if part == "." || part == ".." {
		return false
	}
	return githubSegmentPattern.MatchString(part)
}

func (s *service) githubStatus(w http.ResponseWriter, _ *http.Request) {
	if s.githubApp == nil {
		writeJSON(w, 200, map[string]any{"configured": false, "slug": ""})
		return
	}
	writeJSON(w, 200, map[string]any{"configured": true, "slug": s.githubApp.slug})
}

func (s *service) githubAppStart(w http.ResponseWriter, r *http.Request) {
	if s.githubApp == nil {
		s.fail(w, 422, errors.New("GitHub App is not configured on this Factory"))
		return
	}
	state := randomHex(24)
	cookieSecret := randomHex(24)
	cookieHash := sha256.Sum256([]byte(cookieSecret))
	now := s.now()
	ttl := s.cfg.githubIntentTTL
	if ttl <= 0 {
		s.fail(w, 500, errors.New("github.intent_ttl_seconds must be positive"))
		return
	}

	s.githubMu.Lock()
	for key, intent := range s.githubIntents {
		if !now.Before(intent.expiresAt) {
			delete(s.githubIntents, key)
		}
	}
	if len(s.githubIntents) >= s.cfg.githubMaxActiveIntents {
		s.githubMu.Unlock()
		s.fail(w, 429, errors.New("too many pending GitHub connection flows; try again shortly"))
		return
	}
	s.githubIntents[state] = githubInstallIntent{cookieHash: cookieHash, expiresAt: now.Add(ttl)}
	s.githubMu.Unlock()

	setGitHubStateCookie(w, r, cookieSecret, int(ttl.Seconds()))
	webBase := strings.TrimRight(s.githubWebURL, "/")
	if webBase == "" {
		webBase = "https://github.com"
	}
	installURL := fmt.Sprintf("%s/apps/%s/installations/new?state=%s", webBase, url.PathEscape(s.githubApp.slug), url.QueryEscape(state))
	writeJSON(w, 200, map[string]string{"url": installURL})
}

func (s *service) githubAppCallback(w http.ResponseWriter, r *http.Request) {
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	respondError := func(status int, msg string) {
		setGitHubStateCookie(w, r, "", -1)
		if wantsJSON {
			s.fail(w, status, errors.New(msg))
			return
		}
		http.Redirect(w, r, "/#connectors?github_error="+url.QueryEscape(msg), http.StatusSeeOther)
	}
	if s.githubApp == nil {
		respondError(422, "GitHub App is not configured on this Factory")
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	rawInstallID := strings.TrimSpace(r.URL.Query().Get("installation_id"))
	cookie, err := r.Cookie(githubStateCookieName)
	if state == "" || err != nil || strings.TrimSpace(cookie.Value) == "" {
		respondError(400, "GitHub connection state or browser cookie is missing; start the connection from Connectors again")
		return
	}

	s.githubMu.Lock()
	intent, exists := s.githubIntents[state]
	if exists {
		delete(s.githubIntents, state)
	}
	s.githubMu.Unlock()

	if !exists || !s.now().Before(intent.expiresAt) {
		respondError(400, "GitHub connection state is unknown or expired; start the connection from Connectors again")
		return
	}
	gotHash := sha256.Sum256([]byte(cookie.Value))
	if subtle.ConstantTimeCompare(gotHash[:], intent.cookieHash[:]) != 1 {
		respondError(403, "GitHub connection browser check failed; start the connection from Connectors again")
		return
	}
	installationID, err := strconv.ParseInt(rawInstallID, 10, 64)
	if err != nil || installationID <= 0 {
		respondError(400, "GitHub callback did not include a valid installation_id")
		return
	}
	if _, err = s.githubApp.verifyInstallation(r.Context(), installationID); err != nil {
		respondError(403, fmt.Sprintf("GitHub installation %d could not be verified: %v", installationID, err))
		return
	}
	setGitHubStateCookie(w, r, "", -1)
	if wantsJSON {
		writeJSON(w, 200, map[string]any{"installation_id": installationID})
		return
	}
	http.Redirect(w, r, "/#connectors?github_installation_id="+strconv.FormatInt(installationID, 10), http.StatusSeeOther)
}

func setGitHubStateCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	// Local Factory kind ingress uses http://localhost; Secure tracks TLS or X-Forwarded-Proto.
	http.SetCookie(w, &http.Cookie{
		Name:     githubStateCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), schemeHTTPS),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *service) listGitHubInstallationRepos(w http.ResponseWriter, r *http.Request) {
	if s.githubApp == nil {
		s.fail(w, 422, errors.New("GitHub App is not configured on this Factory"))
		return
	}
	installationID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || installationID <= 0 {
		s.fail(w, 400, errors.New("installation id must be a positive integer"))
		return
	}
	account, err := s.githubApp.verifyInstallation(r.Context(), installationID)
	if err != nil {
		s.fail(w, 403, err)
		return
	}
	var result struct {
		Repositories []githubRepoMeta `json:"repositories"`
	}
	if _, err = s.githubApp.callInstallation(r.Context(), installationID, http.MethodGet, "/installation/repositories?per_page=100", nil, &result); err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"installation_id": installationID,
		"account":         account,
		"repositories":    result.Repositories,
	})
}

func (s *service) importPublicGitHubRepo(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TimeoutSeconds *int   `json:"timeout_seconds"`
		ApprovePublish *bool  `json:"approve_publish"`
		Name           string `json:"name"`
		URL            string `json:"url"`
		DefaultBranch  string `json:"default_branch"`
		SetupCommand   string `json:"setup_command"`
		TimeoutMode    string `json:"timeout_mode"`
	}
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	name := strings.TrimSpace(in.Name)
	if !repositoryName.MatchString(name) {
		s.fail(w, 400, errors.New("a repository name has 1 to 63 characters: lower-case letters, digits, '-' and '.', starting and ending with a letter or digit"))
		return
	}
	if _, err := s.loadRepository(r.Context(), name); err == nil {
		s.fail(w, 409, fmt.Errorf("repository %q already exists", name))
		return
	} else if !errors.Is(err, errNotFound) {
		s.fail(w, 502, err)
		return
	}
	canonical, owner, repoName, err := canonicalGitHubURL(in.URL)
	if err != nil {
		s.fail(w, 400, err)
		return
	}
	branch := strings.TrimSpace(in.DefaultBranch)
	meta, err := s.verifyGitHubAccess(r.Context(), canonical, owner, repoName, branch, "")
	if err != nil {
		s.fail(w, 422, err)
		return
	}
	if branch == "" {
		branch = meta.DefaultBranch
	}
	if branch == "" {
		branch = defaultBranch
	}
	timeoutSeconds, timeoutMode, err := resolveRepoTimeout(s.cfg.defaultTimeoutSeconds, s.cfg.defaultTimeoutMode, in.TimeoutSeconds, in.TimeoutMode)
	if err != nil {
		s.fail(w, 400, err)
		return
	}
	approvePublish := false
	if in.ApprovePublish != nil {
		approvePublish = *in.ApprovePublish
	}
	repoID := meta.ID
	stored := repository{
		Name:               name,
		Kind:               kindGitHub,
		URL:                canonical,
		DefaultBranch:      branch,
		SetupCommand:       in.SetupCommand,
		Credential:         credentialNone,
		TimeoutSeconds:     timeoutSeconds,
		TimeoutMode:        timeoutMode,
		ApprovePublish:     approvePublish,
		GitHubRepositoryID: &repoID,
	}
	if err = s.kube.DeleteSecret(r.Context(), credentialSecret(name)); err != nil {
		s.fail(w, 502, err)
		return
	}
	if err = s.blobs.putJSON(r.Context(), repositoryObject(name), stored, "connectors", ""); err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, stored)
}

func (s *service) selectGitHubAppRepo(w http.ResponseWriter, r *http.Request) {
	if s.githubApp == nil {
		s.fail(w, 422, errors.New("GitHub App is not configured on this Factory"))
		return
	}
	var in struct {
		TimeoutSeconds *int   `json:"timeout_seconds"`
		ApprovePublish *bool  `json:"approve_publish"`
		Name           string `json:"name"`
		FullName       string `json:"full_name"`
		DefaultBranch  string `json:"default_branch"`
		SetupCommand   string `json:"setup_command"`
		TimeoutMode    string `json:"timeout_mode"`
		InstallationID int64  `json:"installation_id"`
	}
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	name := strings.TrimSpace(in.Name)
	if !repositoryName.MatchString(name) {
		s.fail(w, 400, errors.New("a repository name has 1 to 63 characters: lower-case letters, digits, '-' and '.', starting and ending with a letter or digit"))
		return
	}
	if in.InstallationID <= 0 {
		s.fail(w, 400, errors.New("installation_id must be positive"))
		return
	}
	if _, err := s.loadRepository(r.Context(), name); err == nil {
		s.fail(w, 409, fmt.Errorf("repository %q already exists", name))
		return
	} else if !errors.Is(err, errNotFound) {
		s.fail(w, 502, err)
		return
	}
	canonical, owner, repoName, err := canonicalGitHubURL("https://github.com/" + strings.TrimPrefix(strings.TrimSpace(in.FullName), "/"))
	if err != nil {
		s.fail(w, 400, err)
		return
	}
	if _, err = s.githubApp.verifyInstallation(r.Context(), in.InstallationID); err != nil {
		s.fail(w, 403, err)
		return
	}
	token, err := s.githubApp.installationToken(r.Context(), in.InstallationID)
	if err != nil {
		s.fail(w, 502, err)
		return
	}
	branch := strings.TrimSpace(in.DefaultBranch)
	meta, err := s.verifyGitHubAccess(r.Context(), canonical, owner, repoName, branch, token)
	if err != nil {
		s.fail(w, 422, err)
		return
	}
	if branch == "" {
		branch = meta.DefaultBranch
	}
	if branch == "" {
		branch = defaultBranch
	}
	timeoutSeconds, timeoutMode, err := resolveRepoTimeout(s.cfg.defaultTimeoutSeconds, s.cfg.defaultTimeoutMode, in.TimeoutSeconds, in.TimeoutMode)
	if err != nil {
		s.fail(w, 400, err)
		return
	}
	credential := credentialRead
	if meta.Permissions.Push {
		credential = credentialReadWrite
	}
	approvePublish := false
	if in.ApprovePublish != nil {
		approvePublish = *in.ApprovePublish
	}
	installID := in.InstallationID
	repoID := meta.ID
	stored := repository{
		Name:                 name,
		Kind:                 kindGitHub,
		URL:                  canonical,
		DefaultBranch:        branch,
		SetupCommand:         in.SetupCommand,
		Credential:           credential,
		TimeoutSeconds:       timeoutSeconds,
		TimeoutMode:          timeoutMode,
		ApprovePublish:       approvePublish,
		GitHubInstallationID: &installID,
		GitHubRepositoryID:   &repoID,
	}
	if err = s.kube.DeleteSecret(r.Context(), credentialSecret(name)); err != nil {
		s.fail(w, 502, err)
		return
	}
	if err = s.blobs.putJSON(r.Context(), repositoryObject(name), stored, "connectors", ""); err != nil {
		s.fail(w, 502, err)
		return
	}
	writeJSON(w, 200, stored)
}

func (s *service) verifyGitHubAccess(ctx context.Context, canonicalURL, owner, repo, branch, token string) (githubRepoMeta, error) {
	var meta githubRepoMeta
	client := noRedirectClient(s.http)
	apiBase := strings.TrimRight(s.githubAPI, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo), http.NoBody)
	if err != nil {
		return meta, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", githubMediaType)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	resp, err := client.Do(req)
	if err != nil {
		return meta, errors.New("GitHub API check failed: GitHub is not reachable")
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, s.cfg.githubMaxRepoMetadataBytes))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return meta, readErr
	}
	if closeErr != nil {
		return meta, closeErr
	}
	if resp.StatusCode/100 != 2 {
		var failure struct {
			Message string `json:"message"`
		}
		var msg string
		if unmarshalErr := json.Unmarshal(data, &failure); unmarshalErr == nil {
			msg = scrubSecret(failure.Message, token)
		} else {
			msg = scrubSecret(strings.TrimSpace(string(data)), token)
		}
		if msg == "" {
			msg = resp.Status
		}
		return meta, fmt.Errorf("GitHub API check failed (%s): %s", resp.Status, msg)
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, fmt.Errorf("decoding GitHub repository metadata: %w", err)
	}
	if meta.ID <= 0 {
		return meta, errors.New("GitHub repository metadata did not include a repository ID")
	}
	if token != "" && !meta.Permissions.Pull {
		return meta, errors.New("GitHub App installation lacks read permission for this repository")
	}
	if branch != "" {
		branchReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo)+"/branches/"+url.PathEscape(branch), http.NoBody)
		if err != nil {
			return meta, err
		}
		if token != "" {
			branchReq.Header.Set("Authorization", "Bearer "+token)
		}
		branchReq.Header.Set("Accept", githubMediaType)
		branchReq.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		branchResp, err := client.Do(branchReq)
		if err != nil {
			return meta, errors.New("GitHub branch check failed: GitHub is not reachable")
		}
		_, copyErr := io.Copy(io.Discard, io.LimitReader(branchResp.Body, s.cfg.githubMaxBranchResponseBytes))
		branchCloseErr := branchResp.Body.Close()
		if copyErr != nil {
			return meta, copyErr
		}
		if branchCloseErr != nil {
			return meta, branchCloseErr
		}
		if branchResp.StatusCode/100 != 2 {
			return meta, fmt.Errorf("branch %q was not found or is not accessible on GitHub (%s)", branch, branchResp.Status)
		}
	}
	if err := s.probeGitUploadPack(ctx, canonicalURL, owner, repo, token); err != nil {
		return meta, err
	}
	return meta, nil
}

func (s *service) probeGitUploadPack(ctx context.Context, canonicalURL, owner, repo, token string) error {
	probeURL := canonicalURL + "/info/refs?service=git-upload-pack"
	if strings.TrimSpace(s.githubGitBase) != "" {
		probeURL = strings.TrimRight(s.githubGitBase, "/") + "/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + ".git/info/refs?service=git-upload-pack"
	}
	probeCtx, cancel := context.WithTimeout(ctx, s.cfg.githubAPITimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, http.NoBody)
	if err != nil {
		return err
	}
	if token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		req.Header.Set("Authorization", "Basic "+basic)
	}
	req.Header.Set("User-Agent", "git/2.45.0")
	client := noRedirectClient(s.http)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("git transport check failed: %s", scrubSecret(err.Error(), token))
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(s.cfg.githubMaxUploadPackProbeBytes)))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("reading git transport probe: %s", scrubSecret(readErr.Error(), token))
	}
	if closeErr != nil {
		return fmt.Errorf("closing git transport probe: %s", scrubSecret(closeErr.Error(), token))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("git transport check refused access with HTTP %d", resp.StatusCode)
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "application/x-git-upload-pack-advertisement" {
		return fmt.Errorf("git transport check returned unexpected content type %q", mediaType)
	}
	if !validGitPktLine(body) {
		return errors.New("git transport check returned invalid upload-pack framing")
	}
	return nil
}

func validGitPktLine(body []byte) bool {
	if len(body) < 4 {
		return false
	}
	n, err := strconv.ParseInt(string(body[:4]), 16, 32)
	if err != nil || n < 4 || int(n) > len(body) {
		return false
	}
	return strings.Contains(string(body[:n]), "# service=git-upload-pack")
}
