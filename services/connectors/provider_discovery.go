package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type providerCapabilities struct {
	Read    bool `json:"read"`
	Write   bool `json:"write"`
	Review  bool `json:"review"`
	Comment bool `json:"comment"`
	CatchUp bool `json:"catch_up"`
}

type discoveredRepository struct {
	Provider      string               `json:"provider"`
	Instance      string               `json:"instance"`
	Namespace     string               `json:"namespace"`
	RemoteID      string               `json:"remote_id"`
	URL           string               `json:"url"`
	DefaultBranch string               `json:"default_branch"`
	Name          string               `json:"name"`
	Capabilities  providerCapabilities `json:"capabilities"`
}

func (s *service) discoverProviderRepositories(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if !isExternalProviderKind(kind) {
		s.fail(w, 404, errors.New("unsupported Git provider"))
		return
	}
	var in struct {
		Instance string `json:"instance"`
		Token    string `json:"token"`
	}
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	instance, err := validateDiscoveryInstance(kind, in.Instance)
	if err != nil {
		s.fail(w, 400, err)
		return
	}
	token := strings.TrimSpace(in.Token)
	if token == "" {
		s.fail(w, 400, errors.New("token is required for provider discovery"))
		return
	}
	repos, err := s.discoverProviderPages(r, kind, instance, token)
	if err != nil {
		s.fail(w, 502, fmt.Errorf("%s discovery failed: %s", kind, scrubProviderSecrets(err.Error(), token)))
		return
	}
	writeJSON(w, 200, map[string]any{"repositories": repos})
}

func validateDiscoveryInstance(kind, raw string) (*url.URL, error) {
	instance, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (instance.Scheme != schemeHTTP && instance.Scheme != schemeHTTPS) || instance.Host == "" || instance.User != nil || instance.RawQuery != "" || instance.Fragment != "" {
		return nil, errors.New("instance must be an http or https provider URL without credentials, query, or fragment")
	}
	if kind != kindAzure && instance.Path != "" {
		return nil, errors.New("instance must not include a path for this provider")
	}
	if kind == kindAzure && strings.Trim(instance.Path, "/") == "" {
		return nil, errors.New("the Azure instance must include the organization path")
	}
	return instance, nil
}

func discoveryStart(kind string, instance *url.URL) string {
	switch kind {
	case kindGitLab:
		return instance.String() + "/api/v4/projects?membership=true&simple=true&per_page=100"
	case kindForgejo, kindGitea:
		return instance.String() + "/api/v1/user/repos?limit=100"
	case kindBitbucket:
		return providerAPIBase(kind, instance.String()) + "/2.0/repositories?role=member&pagelen=100"
	case kindAzure:
		return instance.String() + "/_apis/git/repositories?api-version=7.1"
	}
	return ""
}

func discoveryPathPrefix(kind string, instance *url.URL) string {
	switch kind {
	case kindGitLab:
		return "/api/v4/projects"
	case kindForgejo, kindGitea:
		return "/api/v1/user/repos"
	case kindBitbucket:
		return "/2.0/repositories"
	case kindAzure:
		return strings.TrimRight(instance.Path, "/") + "/_apis/git/repositories"
	}
	return ""
}

func safeDiscoveryURL(kind string, instance *url.URL, raw string) (*url.URL, error) {
	target, err := url.Parse(raw)
	apiBase, baseErr := url.Parse(providerAPIBase(kind, instance.String()))
	prefix := strings.TrimRight(discoveryPathPrefix(kind, instance), "/")
	if baseErr != nil || err != nil || target.Scheme != apiBase.Scheme || !strings.EqualFold(target.Host, apiBase.Host) || target.User != nil || target.Fragment != "" || !(target.Path == prefix || strings.HasPrefix(target.Path, prefix+"/")) {
		return nil, errors.New("provider discovery pagination left the registered instance")
	}
	return &url.URL{Scheme: apiBase.Scheme, Host: apiBase.Host, Path: target.Path, RawPath: target.RawPath, RawQuery: target.RawQuery}, nil
}

func setDiscoveryAuthorization(req *http.Request, kind, token string) {
	switch kind {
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

func (s *service) discoverProviderPages(r *http.Request, kind string, instance *url.URL, token string) ([]discoveredRepository, error) {
	next, seen := discoveryStart(kind, instance), map[string]bool{}
	repositories := []discoveredRepository{}
	for next != "" {
		target, err := safeDiscoveryURL(kind, instance, next)
		if err != nil {
			return nil, err
		}
		pageKey := canonicalPageKey(target)
		if seen[pageKey] {
			return nil, errors.New("provider returned a repeated pagination URL")
		}
		seen[pageKey] = true
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "", http.NoBody)
		if err != nil {
			return nil, err
		}
		req.URL = target
		setDiscoveryAuthorization(req, kind, token)
		resp, err := noRedirectClient(s.http).Do(req)
		if err != nil {
			return nil, errors.New("provider is not reachable")
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, s.cfg.githubMaxAPIResponseBytes))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("provider answered %s: %s", resp.Status, strings.TrimSpace(string(data)))
		}
		page, bodyNext, err := decodeDiscoveryPage(kind, instance.String(), data)
		if err != nil {
			return nil, err
		}
		repositories = append(repositories, page...)
		next = bodyNext
		if next == "" {
			next = discoveryHeaderNext(kind, target, resp.Header)
		}
	}
	return repositories, nil
}

func discoveryHeaderNext(kind string, current *url.URL, header http.Header) string {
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

func nextLink(raw string) string {
	for _, part := range strings.Split(raw, ",") {
		pieces := strings.Split(part, ";")
		if len(pieces) > 1 && strings.Contains(pieces[1], `rel="next"`) {
			return strings.Trim(strings.TrimSpace(pieces[0]), "<>")
		}
	}
	return ""
}

func decodeDiscoveryPage(kind, instance string, data []byte) ([]discoveredRepository, string, error) {
	var rows []map[string]any
	next := ""
	switch kind {
	case kindGitLab, kindForgejo, kindGitea:
		if err := json.Unmarshal(data, &rows); err != nil {
			return nil, "", err
		}
	case kindBitbucket:
		var page struct {
			Next   string           `json:"next"`
			Values []map[string]any `json:"values"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, "", err
		}
		rows, next = page.Values, page.Next
	case kindAzure:
		var page struct {
			Value []map[string]any `json:"value"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, "", err
		}
		rows = page.Value
	}
	out := make([]discoveredRepository, 0, len(rows))
	for _, row := range rows {
		if repo, ok := decodeDiscoveredRepository(kind, instance, row); ok {
			out = append(out, repo)
		}
	}
	return out, next, nil
}

func decodeDiscoveredRepository(kind, instance string, row map[string]any) (discoveredRepository, bool) {
	repo := discoveredRepository{Provider: kind, Instance: instance, DefaultBranch: defaultBranch}
	switch kind {
	case kindGitLab:
		repo.RemoteID, repo.URL, repo.DefaultBranch = valueString(row["id"]), valueString(row["http_url_to_repo"]), valueString(row["default_branch"])
		full := valueString(row["path_with_namespace"])
		parts := strings.Split(full, "/")
		if len(parts) > 1 {
			repo.Name, repo.Namespace = parts[len(parts)-1], strings.Join(parts[:len(parts)-1], "/")
		}
		level := maxAccessLevel(row)
		repo.Capabilities = providerCapabilities{Read: level >= 10, Write: level >= 30, Review: level >= 30, Comment: level >= 20, CatchUp: true}
	case kindForgejo, kindGitea:
		repo.RemoteID, repo.URL, repo.DefaultBranch = valueString(row["id"]), valueString(row["clone_url"]), valueString(row["default_branch"])
		full := valueString(row["full_name"])
		repo.Namespace, repo.Name, _ = strings.Cut(full, "/")
		pull, push := nestedBool(row, "permissions", "pull"), nestedBool(row, "permissions", "push")
		repo.Capabilities = providerCapabilities{Read: pull, Write: push, Review: push, Comment: pull, CatchUp: true}
	case kindBitbucket:
		repo.RemoteID = valueString(row["uuid"])
		full := valueString(row["full_name"])
		repo.Namespace, repo.Name, _ = strings.Cut(full, "/")
		repo.DefaultBranch = nestedString(row, "mainbranch", "name")
		repo.URL = cloneLink(row, "https")
		repo.Capabilities = providerCapabilities{Read: true, Comment: true}
	case kindAzure:
		repo.RemoteID, repo.Name, repo.URL = valueString(row["id"]), valueString(row["name"]), valueString(row["remoteUrl"])
		repo.Namespace = nestedString(row, "project", "name")
		repo.DefaultBranch = strings.TrimPrefix(valueString(row["defaultBranch"]), "refs/heads/")
		repo.Capabilities = providerCapabilities{Read: true, Comment: true}
	}
	if repo.DefaultBranch == "" {
		repo.DefaultBranch = defaultBranch
	}
	return repo, repo.RemoteID != "" && repo.Name != "" && validDiscoveredCloneURL(kind, instance, repo.URL)
}

func validDiscoveredCloneURL(kind, instance, raw string) bool {
	clone, err := url.Parse(raw)
	if err != nil || clone.User != nil || (clone.Scheme != schemeHTTP && clone.Scheme != schemeHTTPS) {
		return false
	}
	base, err := url.Parse(instance)
	if err != nil {
		return false
	}
	if kind == kindBitbucket && strings.EqualFold(base.Hostname(), "bitbucket.org") {
		return clone.Scheme == schemeHTTPS && strings.EqualFold(clone.Hostname(), "bitbucket.org")
	}
	return clone.Scheme == base.Scheme && strings.EqualFold(clone.Host, base.Host)
}

func nestedBool(value map[string]any, path ...string) bool {
	var at any = value
	for _, key := range path {
		object, ok := at.(map[string]any)
		if !ok {
			return false
		}
		at = object[key]
	}
	result, _ := at.(bool)
	return result
}

func maxAccessLevel(row map[string]any) int {
	a := int(nestedNumber(row, "permissions", "project_access", "access_level"))
	b := int(nestedNumber(row, "permissions", "group_access", "access_level"))
	if b > a {
		return b
	}
	return a
}

func nestedNumber(value map[string]any, path ...string) float64 {
	var at any = value
	for _, key := range path {
		object, ok := at.(map[string]any)
		if !ok {
			return 0
		}
		at = object[key]
	}
	result, _ := at.(float64)
	return result
}

func cloneLink(row map[string]any, name string) string {
	links, _ := row["links"].(map[string]any)
	clones, _ := links["clone"].([]any)
	for _, item := range clones {
		link, _ := item.(map[string]any)
		if valueString(link["name"]) == name {
			return valueString(link["href"])
		}
	}
	return ""
}
