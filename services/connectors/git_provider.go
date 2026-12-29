package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// apiPullRequestProvider keeps provider-specific HTTP details at the connector boundary.
// The credential is read for each operation so rotation takes effect without restarting.
type apiPullRequestProvider struct {
	s    *service
	kind string
}

type providerPull struct {
	Links struct {
		HTML struct {
			Href string `json:"href"`
		} `json:"html"`
	} `json:"links"`
	WebURL        string `json:"web_url"`
	HTMLURL       string `json:"html_url"`
	URL           string `json:"url"`
	State         string `json:"state"`
	Status        string `json:"status"`
	Title         string `json:"title"`
	Body          string `json:"body"`
	Description   string `json:"description"`
	Number        int    `json:"number"`
	IID           int    `json:"iid"`
	ID            int    `json:"id"`
	PullRequestID int    `json:"pullRequestId"`
}

func (p apiPullRequestProvider) token(ctx context.Context, repo *repository) (string, error) {
	if repo.Credential == credentialNone {
		return "", nil
	}
	secret, err := p.s.kube.Secret(ctx, credentialSecret(repo.Name))
	if err != nil {
		return "", fmt.Errorf("reading repository credential: %w", err)
	}
	token := strings.TrimSpace(secret["token"])
	if token == "" {
		return "", errors.New("repository credential is empty")
	}
	return token, nil
}

func (p apiPullRequestProvider) call(ctx context.Context, repo *repository, method, endpoint string, in, out any) (err error) {
	var body io.Reader = http.NoBody
	if in != nil {
		encoded, marshalErr := json.Marshal(in)
		if marshalErr != nil {
			return marshalErr
		}
		body = bytes.NewReader(encoded)
	}
	target, err := p.safeEndpoint(repo, endpoint)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, "", body)
	if err != nil {
		return err
	}
	req.URL = target
	token, err := p.token(ctx, repo)
	if err != nil {
		return err
	}
	p.authorize(req, token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := noRedirectClient(p.s.http).Do(req)
	if err != nil {
		return fmt.Errorf("%s is not reachable", p.kind)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, p.s.cfg.githubMaxAPIResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s answered %s: %s", p.kind, resp.Status, scrubProviderSecrets(strings.TrimSpace(string(data)), token))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (p apiPullRequestProvider) authorize(req *http.Request, token string) {
	switch p.kind {
	case kindGitLab:
		req.Header.Set("PRIVATE-TOKEN", token)
	case kindForgejo, kindGitea:
		req.Header.Set("Authorization", "token "+token)
	case kindBitbucket:
		if strings.Contains(token, ":") {
			req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(token)))
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	case kindAzure:
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(":"+token)))
	}
}

func scrubProviderSecrets(text, token string) string {
	secrets := []string{token, base64.StdEncoding.EncodeToString([]byte(token)), base64.StdEncoding.EncodeToString([]byte(":" + token))}
	for _, secret := range secrets {
		text = scrubSecret(text, secret)
	}
	return text
}

func providerAPIBase(kind, instance string) string {
	if kind == kindBitbucket {
		parsed, err := url.Parse(instance)
		if err == nil && strings.EqualFold(parsed.Hostname(), "bitbucket.org") {
			return "https://api.bitbucket.org"
		}
	}
	return strings.TrimRight(instance, "/")
}

func (p apiPullRequestProvider) safeEndpoint(repo *repository, endpoint string) (*url.URL, error) {
	instance, err := url.Parse(repo.Instance)
	if err != nil || (instance.Scheme != schemeHTTP && instance.Scheme != schemeHTTPS) || instance.Host == "" || instance.User != nil {
		return nil, errors.New("registered provider instance is invalid")
	}
	target, err := url.Parse(endpoint)
	apiBase, baseErr := url.Parse(providerAPIBase(p.kind, repo.Instance))
	if baseErr != nil || err != nil || target.Scheme != apiBase.Scheme || !strings.EqualFold(target.Host, apiBase.Host) || target.User != nil || target.Fragment != "" {
		return nil, errors.New("provider API endpoint left the registered instance")
	}
	if path.Clean(target.Path) != target.Path || strings.Contains(strings.ToLower(target.EscapedPath()), "%2e%2e") {
		return nil, errors.New("provider API endpoint has an unsafe path")
	}
	allowedPrefix := ""
	switch p.kind {
	case kindGitLab:
		allowedPrefix = "/api/v4/projects/" + repo.RemoteID
	case kindForgejo, kindGitea:
		repoPath, pathErr := p.repoPath(repo)
		if pathErr != nil {
			return nil, pathErr
		}
		allowedPrefix = "/api/v1/repos/" + repoPath
	case kindBitbucket:
		repoPath, pathErr := p.repoPath(repo)
		if pathErr != nil {
			return nil, pathErr
		}
		allowedPrefix = "/2.0/repositories/" + repoPath + "/pullrequests"
	case kindAzure:
		allowedPrefix = strings.TrimRight(instance.Path, "/") + "/" + url.PathEscape(repo.Namespace) + "/_apis/git/repositories/" + url.PathEscape(repo.RemoteID) + "/pullrequests"
	}
	allowedPrefix = strings.TrimRight(allowedPrefix, "/")
	if allowedPrefix == "" || !(target.Path == allowedPrefix || strings.HasPrefix(target.Path, allowedPrefix+"/")) {
		return nil, errors.New("provider API endpoint is outside the registered repository")
	}
	return &url.URL{Scheme: apiBase.Scheme, Host: apiBase.Host, Path: target.Path, RawPath: target.RawPath, RawQuery: target.RawQuery}, nil
}

func (p apiPullRequestProvider) getPage(ctx context.Context, repo *repository, endpoint string, out any) (next string, err error) {
	target, err := p.safeEndpoint(repo, endpoint)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "", http.NoBody)
	if err != nil {
		return "", err
	}
	req.URL = target
	token, err := p.token(ctx, repo)
	if err != nil {
		return "", err
	}
	p.authorize(req, token)
	resp, err := noRedirectClient(p.s.http).Do(req)
	if err != nil {
		return "", fmt.Errorf("%s is not reachable", p.kind)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, p.s.cfg.githubMaxAPIResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("%s answered %s: %s", p.kind, resp.Status, scrubProviderSecrets(strings.TrimSpace(string(data)), token))
	}
	if unmarshalErr := json.Unmarshal(data, out); unmarshalErr != nil {
		return "", unmarshalErr
	}
	return providerPageNext(p.kind, target, resp.Header), nil
}

func providerPageNext(kind string, current *url.URL, header http.Header) string {
	if linked := nextLink(header.Get("Link")); linked != "" {
		return linked
	}
	next := *current
	query := next.Query()
	if page := strings.TrimSpace(header.Get("X-Next-Page")); page != "" {
		query.Set("page", page)
		next.RawQuery = query.Encode()
		return next.String()
	}
	if kind == kindAzure {
		if cursor := strings.TrimSpace(header.Get("X-MS-ContinuationToken")); cursor != "" {
			query.Set("continuationToken", cursor)
			next.RawQuery = query.Encode()
			return next.String()
		}
	}
	return ""
}

func canonicalPageKey(target *url.URL) string {
	normalized := *target
	normalized.RawQuery = normalized.Query().Encode()
	normalized.Fragment = ""
	return normalized.String()
}

func (p apiPullRequestProvider) repoPath(repo *repository) (string, error) {
	u, err := url.Parse(repo.URL)
	if err != nil {
		return "", err
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/"), "/")
	if len(parts) < 2 {
		return "", errors.New("repository URL has no owner and repository")
	}
	return strings.Join(parts[len(parts)-2:], "/"), nil
}

func (p apiPullRequestProvider) endpoint(repo *repository, number int, comments bool) (string, error) {
	suffix := ""
	if number > 0 {
		suffix = "/" + strconv.Itoa(number)
	}
	if comments {
		suffix += "/comments"
	}
	switch p.kind {
	case kindGitLab:
		base := repo.Instance + "/api/v4/projects/" + url.PathEscape(repo.RemoteID) + "/merge_requests" + suffix
		if comments {
			base = strings.TrimSuffix(base, "/comments") + "/notes"
		}
		return base, nil
	case kindForgejo, kindGitea:
		path, err := p.repoPath(repo)
		return repo.Instance + "/api/v1/repos/" + path + "/pulls" + suffix, err
	case kindBitbucket:
		path, err := p.repoPath(repo)
		return providerAPIBase(p.kind, repo.Instance) + "/2.0/repositories/" + path + "/pullrequests" + suffix, err
	case kindAzure:
		base := repo.Instance + "/" + url.PathEscape(repo.Namespace) + "/_apis/git/repositories/" + url.PathEscape(repo.RemoteID) + "/pullrequests" + suffix
		if comments {
			base = strings.TrimSuffix(base, "/comments") + "/threads"
		}
		return base + "?api-version=7.1", nil
	default:
		return "", fmt.Errorf("unsupported provider %q", p.kind)
	}
}

func (p apiPullRequestProvider) open(ctx context.Context, pod *devPod, repo *repository, title, body string) (number int, address string, err error) {
	endpoint, err := p.endpoint(repo, 0, false)
	if err != nil {
		return 0, "", err
	}
	request := map[string]any{"title": title, "body": body, "head": pod.WorkBranch, "base": pod.SourceBranch}
	switch p.kind {
	case kindGitLab:
		request = map[string]any{"title": title, "description": body, "source_branch": pod.WorkBranch, "target_branch": pod.SourceBranch}
	case kindBitbucket:
		request = map[string]any{"title": title, "description": body, "source": map[string]any{"branch": map[string]string{"name": pod.WorkBranch}}, "destination": map[string]any{"branch": map[string]string{"name": pod.SourceBranch}}}
	case kindAzure:
		request = map[string]any{"title": title, "description": body, "sourceRefName": "refs/heads/" + pod.WorkBranch, "targetRefName": "refs/heads/" + pod.SourceBranch}
	}
	var pull providerPull
	if err := p.call(ctx, repo, http.MethodPost, endpoint, request, &pull); err != nil {
		return 0, "", err
	}
	number, address = pull.Number, pull.HTMLURL
	if p.kind == kindGitLab {
		number, address = pull.IID, pull.WebURL
	}
	if p.kind == kindBitbucket {
		number, address = pull.ID, pull.Links.HTML.Href
	}
	if p.kind == kindAzure {
		number, address = pull.PullRequestID, pull.URL
	}
	if number <= 0 {
		return 0, "", fmt.Errorf("%s returned no change-request ID", p.kind)
	}
	return number, address, nil
}

func (p apiPullRequestProvider) edit(ctx context.Context, repo *repository, pr *pullRequest) error {
	endpoint, err := p.endpoint(repo, pr.Number, false)
	if err != nil {
		return err
	}
	request := map[string]any{"title": pr.Title, "body": pr.Body}
	method := http.MethodPatch
	if p.kind == kindGitLab || p.kind == kindBitbucket || p.kind == kindAzure {
		request = map[string]any{"title": pr.Title, "description": pr.Body}
	}
	if p.kind == kindBitbucket {
		method = http.MethodPut
	}
	return p.call(ctx, repo, method, endpoint, request, nil)
}

func (p apiPullRequestProvider) read(ctx context.Context, repo *repository, pr *pullRequest) (map[string]any, error) {
	endpoint, err := p.endpoint(repo, pr.Number, false)
	if err != nil {
		return nil, err
	}
	var pull providerPull
	if err := p.call(ctx, repo, http.MethodGet, endpoint, nil, &pull); err != nil {
		return nil, err
	}
	state, address, body := pull.State, pull.HTMLURL, pull.Body
	if p.kind == kindGitLab {
		address, body = pull.WebURL, pull.Description
	}
	if p.kind == kindBitbucket {
		address, body = pull.Links.HTML.Href, pull.Description
	}
	if p.kind == kindAzure {
		state, address, body = pull.Status, pull.URL, pull.Description
	}
	return map[string]any{"number": pr.Number, "url": address, "state": state, "merged": state == requestMerged || state == "completed", "title": pull.Title, "body": body}, nil
}

func (p apiPullRequestProvider) comment(ctx context.Context, repo *repository, pr *pullRequest, body string) error {
	endpoint, err := p.endpoint(repo, pr.Number, true)
	if err != nil {
		return err
	}
	request := map[string]any{"body": body}
	if p.kind == kindAzure {
		request = map[string]any{"comments": []map[string]any{{"content": body, "commentType": 1}}, "status": 1}
	}
	return p.call(ctx, repo, http.MethodPost, endpoint, request, nil)
}
